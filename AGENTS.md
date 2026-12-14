# Agent Guide

## Project

United is a multitenant Terraform HTTP backend designed to run alongside Atlantis. One embedded PocketBase process owns group authentication, encrypted and versioned Terraform state, lock leases, audit, cleanup, and telemetry. The process is replatforming from a Gin/S3/Redis service. On `v2`, `/api` and the Terraform `/state` data plane are live; `main` stays on v0.1 until the final `v2` merge.

Treat state paths, authentication, encryption, key identity, and locking as security- and data-sensitive behavior. Preserve Terraform's HTTP backend contract on `/state/{group}/{name}` and the owner `/download` route.

Before structural work, read [`docs/plans/pocketbase-replatform.md`](docs/plans/pocketbase-replatform.md), the architecture decisions in [`docs/adr/`](docs/adr/), and [`CONTEXT.md`](CONTEXT.md).

## Repository map

- `cmd/united/main.go` — process entry point. Builds PocketBase with `DefaultDataDir` and `DefaultEncryptionEnv`, adds `serve`, `superuser`, `migrate`, the hidden `dev-seed` command, and the `rekey`, `verify`, and `cleanup` offline commands, and loads serve configuration and telemetry inside the serve command's `PreRunE`. `dev-seed` requires `DEV=true`, applies migrations, runs the startup key gate, and prints a seeded group and Terraform credential for local harnesses.
- `internal/wire/` — composition root. `wire.Register` binds the startup key gate to `OnServe` and telemetry shutdown to `OnTerminate`; it imports `internal/migrations` for its side effect. `wire.KeyGate` is exported for offline tooling such as `dev-seed`.
- `internal/config/` — environment-backed runtime configuration and mode checks (`ModeServe`, `ModeCommand`).
- `internal/telemetry/` — optional OpenTelemetry setup, the stdout JSON logger, event envelopes, and attribute redaction.
- `internal/crypto/` — master key parsing, the key sentinel, group data keys, and state envelope helpers.
- `internal/state/` — state names, lifecycle, retention, and lock lease rules.
- `internal/store/` — PocketBase adapter for credentials, groups, encrypted state versions, tombstones, lock leases, audit events, and owner access checks.
- `internal/httpapi/` — Terraform `/state` contract handlers, Basic Auth, the owner `/download` route, error mapping, and the exact `423` lock payload.
- `internal/hooks/` — record validators, request guards, enrichment, and the terminal direct-file-download denial.
- `internal/jobs/` — scheduled maintenance. A per-job single-flight `Guard` makes each job skip rather than overlap, `Register` adds stable cron entries for retention cleanup and group purge, orphan reconciliation, and the state integrity scan, and schedules one one-shot integrity run shortly after serve.
- `internal/offline/` — the offline `rekey`, `verify`, and `cleanup` commands. `Register` binds them to the app root command; each applies migrations and passes the startup key gate before its body, requires `--actor` or `UNITED_ACTOR` when it can write audit, and writes plain stdout lines without starting the server or telemetry.
- `internal/migrations/` — hand-written PocketBase domain schema and migration tests.
- `tests/integration/` — migrated PocketBase test-app harness used by the store and HTTP suites.
- `tests/` — Terraform end-to-end harness. `make -C tests` builds the binary, starts a disposable server, runs the client lifecycle and local-to-HTTP backend migration tests, and drives the lock, method, and size matrix plus force-unlock. Generated state, credentials, and logs stay in git-ignored `tests/.work/`.
- `site/` — Hugo + Hextra user documentation with `go.mod` for the theme module. Build output lives in `site/public/` and `site/resources/`.
- `docs/` — internal working documents: `plans/`, `adr/`, `research/`, `releases/`, and `agents/`.
- `.github/workflows/` — pull-request lint (`golangci`, `pre-commit`), tests (`test`), smoke boot (`smoke`), the Terraform harness (`terraform-v2`) and client matrix (`terraform-matrix`), PR title checks, and tag releases (`goreleaser`).
- `mise.toml`, `Makefile`, `Dockerfile`, `.goreleaser.yaml`, `.air.toml`, `docker-compose.yml` — build and local-development entry points. `docker-compose.yml` keeps LocalStack for future storage tests.
- `dist/`, `tmp/`, `pb_data/`, `site/public/`, `site/resources/` — generated/local content; do not treat them as source.

## Development workflow

Slice work targets the `v2` integration branch. Do not merge replatform work directly to `main`; `main` stays on v0.1 until `v2` merges as the final step after every slice and release gate passes.

Run commands from the repository root.

```bash
# Install the project tooling and local prerequisites
mise install && mise use

# Build the binary
mise run build

# Run with hot rebuild and generated development secrets
make run

# Start or stop optional Docker dependencies (LocalStack)
make runtime
make down

# Run the Go test suite
make test

# Run the Terraform end-to-end harness (Terraform 1.17 by default; TF=tofu switches)
make -C tests
```

`make run` uses Air, which rebuilds `./cmd/united`, runs `united serve`, and inherits a freshly generated `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION`. It does not require AWS, Terraform, or LocalStack. Remove `pb_data/` when you change either secret, because the startup key gate refuses a database whose stored sentinel does not match.

## Validation

Use the narrowest relevant check first, then the broader check when practical:

- Go source changes: run `gofmt` on changed Go files and run `go test ./...`.
- Boot, hooks, migrations, or configuration changes: run `go test ./internal/wire ./internal/migrations`.
- Lint-sensitive changes: run `golangci-lint run ./...` (`mise run lint`), which includes the domain-core `depguard` rule.
- Build or release changes: run `mise run build`.
- Documentation-only changes: run `mise run docs:check` (Markdown lint over `README.md`, `AGENTS.md`, `CONTEXT.md`, `docs/`, and `site/content/`; strict Hugo build; offline link check of the built site and those internal Markdown files), and avoid running infrastructure-dependent tests unnecessarily.

`make -C tests` runs the Terraform harness against a disposable local PocketBase data directory and needs only Terraform or OpenTofu. It does not need Docker, AWS, or LocalStack; never run it against production credentials or resources.

## Configuration and security

Configuration is environment-based. Serve mode requires `UNITED_MASTER_KEY` (standard base64 of exactly 32 bytes) and `UNITED_PB_ENCRYPTION` (exactly 32 characters). Defaults and every other setting are defined in `internal/config/config.go` and documented in `README.md`.

When changing configuration or request handling:

- Keep secrets and credentials out of source, logs, issues, and committed test fixtures.
- Keep `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` independent and escrowed separately. The first wraps group keys and authenticates the key sentinel; the second encrypts PocketBase `_params` at rest.
- Never include a master key, sentinel, wrapped key, group key, state document, password, or lock ID in an error, log record, or response.
- The startup key gate writes the configured `master_key_generation` and a sentinel only on a database with no group keys. It refuses a corruption, generation, or key mismatch. Preserve that fail-closed behavior.
- PocketBase defaults to `UNITED_PB_ENCRYPTION` through `pocketbase.Config.DefaultEncryptionEnv`; do not reintroduce a serve-scoped `encryptionEnv` flag.
- Serve mode passes `--encryptionEnv=UNITED_PB_ENCRYPTION`. Development fallbacks must not weaken production authentication or encryption.
- Update `README.md`, the boot tests, or both when externally visible behavior changes.

## Working agreements

- Write small, focused, idiomatic Go. Prefer standard-library constructs and PocketBase's existing helpers over new abstractions, and keep each package and file to one clear responsibility.
- When in doubt, apply the principle of least astonishment: match Terraform's documented HTTP backend behavior, PocketBase's conventions, and the vocabulary in `CONTEXT.md` so a reader or operator is not surprised.
- Keep It Simple. Don't overthink or solve for hypothetical problems.
- Prefer small, focused changes that follow the existing Go and Makefile patterns.
- If a change alters the repository structure — a new top-level directory, package layout, binary, or generated artifact — update this file in the same change.
- Preserve the MPL-2.0 license headers in source files.
- Do not commit generated binaries, local PocketBase data, Terraform state, credentials, or dependency caches.
- Every hook calls `e.Next()` unless it deliberately replaces the framework action; document and test each replacement.
- Bind cron jobs with stable IDs and never call `RemoveAll`.
- Use GitHub Issues as the source of work items and interact with them through `gh`; see [`docs/agents/issue-tracker.md`](docs/agents/issue-tracker.md).
- Run research loops in subagents and bring back only the findings, keeping the main session's context focused on decisions and edits.
- When validation depends on Docker, AWS, Terraform, or external services, report what was and was not run rather than treating a partial check as complete.

## Agent skills

### Issue tracker

Issues and specs live in GitHub Issues; use the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Domain docs

This is a single-context repo with root `CONTEXT.md` and `docs/adr/`. See `docs/agents/domain.md`.
