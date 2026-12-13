# United

United is a multitenant [Terraform HTTP backend](https://developer.hashicorp.com/terraform/language/backend/http) for teams that run [Atlantis](https://www.runatlantis.io/). One embedded [PocketBase](https://pocketbase.io/) process owns group authentication, encrypted and versioned Terraform state, lock leases, audit, cleanup, and telemetry.

United is being replatformed from a Gin/S3/Redis service to the embedded PocketBase process. On the `v2` integration branch, Slice 1 boots PocketBase and applies the domain migrations, and Slice 2 serves the Terraform `/state/{group}/{name}` contract and the owner `/download` route. `main` stays on v0.1 until `v2` merges as the final release step; until then, `v2` is not a drop-in replacement for v0.1.x.

## Build and run

Requirements: [mise](https://mise.jdx.dev/), Go (installed by mise), and Docker for the optional LocalStack dependencies.

```bash
mise install
mise run build          # builds dist/united
make run                # starts air with generated development secrets
./dist/united serve     # starts an already-built binary
make down               # stops Docker dependencies
```

`make run` generates a fresh `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` for each invocation. Remove `pb_data/` if you change either secret, because the startup key gate refuses a database encrypted with a different master key.

PocketBase commands are available through the same binary:

```bash
./dist/united migrate create "add a collection"
./dist/united migrate collections
./dist/united superuser upsert you@example.com 'a long password'
./dist/united superuser ips
```

## Configuration

Configuration is environment-based. Serve mode requires both secrets.

| Variable | Default | Purpose |
| --- | --- | --- |
| `UNITED_MASTER_KEY` | required | Standard base64 of exactly 32 bytes. Wraps group data keys and authenticates the stored key sentinel. |
| `UNITED_MASTER_KEY_GENERATION` | `1` | Generation recorded by the startup key gate. Increase it when you perform a global rekey. |
| `UNITED_PB_ENCRYPTION` | required | Exactly 32 characters. Encrypts PocketBase `_params` at rest. Escrow it separately from `UNITED_MASTER_KEY`. |
| `UNITED_DATA_DIR` | `./pb_data` | PocketBase data directory. |
| `UNITED_LISTEN_ADDR` | `0.0.0.0:8090` | HTTP listen address used by `serve`. |
| `UNITED_MAX_STATE_SIZE` | `15000000` | Maximum plaintext state size in bytes. |
| `UNITED_LOCK_LEASE_DURATION` | `35m` | Default state lock lease, between `5m` and `24h`. |
| `UNITED_ACTOR` | unset | Optional actor identity recorded for offline operations. |
| `TELEMETRY_ENABLED` | `false` | Enables OpenTelemetry export. Standard `OTEL_*` variables then select exporters and endpoints. |
| `LOG_LEVEL` | `info` | Operational log level (`debug`, `info`, `warn`, `error`). |

`UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` are independent secrets. Losing the PocketBase key makes settings unreadable; losing the master key makes state and the key sentinel unreadable. Back up both outside the PocketBase backup set.

## Documentation

User and operator documentation is a [Hugo](https://gohugo.io/) site in [`site/`](site/) using the [Hextra](https://github.com/imfing/hextra) theme. It follows the [Diátaxis](https://diataxis.fr/) structure: tutorials, how-to guides, reference, and explanation.

```bash
mise run docs:serve     # live preview at http://localhost:1313
mise run docs:build     # strict build into site/public
mise run docs:check     # Markdown lint, strict build, and internal link check
```

Internal working documents:

- Implementation plans are in [`docs/plans/`](docs/plans/).
- Architecture decisions are in [`docs/adr/`](docs/adr/).
- Research notes are in [`docs/research/`](docs/research/); release acceptance records will live in `docs/releases/`.

## Development

```bash
make test               # go test ./...
mise run lint           # golangci-lint run ./...
mise run check:ci       # repository pre-commit checks without golangci-lint
```

The Terraform end-to-end harness builds a disposable server and runs the client lifecycle, the local-to-HTTP backend migration, and the lock, method, and size matrix. `make -C tests` uses Terraform 1.17 by default; set `TF=tofu` for OpenTofu. Generated state, credentials, and logs stay in git-ignored `tests/.work/`.

## Copyright

Copyright (C) 2026 Platform OnDemand, Inc - All Rights Reserved

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at <https://mozilla.org/MPL/2.0/>.
