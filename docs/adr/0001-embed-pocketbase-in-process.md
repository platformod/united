# Embed PocketBase in process as the single United server

## Status

Accepted.

## Context

United currently runs a Gin server that writes encrypted state to S3, uses KMS for encryption, and uses Redis for locks. The replatform replaces all three with one PocketBase process that owns group authentication, encrypted versioned state, lock leases, audit, cleanup, and telemetry while preserving the Terraform HTTP backend contract.

## Decision

United embeds PocketBase v0.40.3 in process. PocketBase owns the only HTTP listener, `/api`, migrations, cron, backups, and the dashboard. United owns `/state/{group}/{name}`, `/download/{group}/{name}/{version}`, hooks, crons, crypto, and offline commands. The domain packages `config`, `telemetry`, `crypto`, and `state` never import PocketBase; only the adapters do. v1 source is removed from the `v2` integration branch in the first implementation slice; `main` stays on v0.1 until `v2` merges as one final step, and v1 survives in the `version-0.1x` branch, its tags, and its releases. The replatform ships as one `v0.2.0` release.

## Consequences

- One process and one SQLite writer are the deployment model; there is no clustering, dual-run, or compatibility shim.
- PocketBase's file storage and SQLite are separate failure domains, so publication is metadata-authoritative and orphan reconciliation is required.
- The Terraform contract is implemented as custom routes on PocketBase's router, not as PocketBase collection endpoints.
- The superuser API is the remote operator surface; only the dashboard is network-isolated.
- Offline recovery commands remain in the same binary but never start the server or OTel.

## Considered Options

- **Keep Gin and add PocketBase beside it.** Rejected: two listeners, two auth models, and a permanent compatibility boundary.
- **Run PocketBase as a separate service.** Rejected: an internal HTTP hop for credential verification, more deployment surface, and no benefit for a single-writer system.
- **Develop on a long-lived parallel-maintenance branch.** Rejected: drift, a big-bang review, and a late integration risk. The `v2` integration branch is not a parallel maintenance line; it receives incremental green slices, while `main` stays the v0.1 production line until the final merge. v1 remains recoverable from its branch and tags.

## Replatform boundaries

The decision above stands unchanged. These boundaries are recorded separately because every implementation slice depends on them, and because the repository changes they cause are visible outside the code.

### One embedded process owns the listener and `/api`

`united serve` starts exactly one PocketBase process. That process owns the HTTP listener, the entire `/api` namespace, and the dashboard. United registers its Terraform routes on PocketBase's router; it never opens a second listener and never proxies `/api` to another process.

### The domain core stays free of the PocketBase framework

The `config`, `telemetry`, `crypto`, and `state` packages do not import `github.com/pocketbase/pocketbase`. Only the adapters and the composition root do. ADR 0002 records the single exception: `internal/crypto` may use PocketBase's pure-Go `tools/security` package for its cipher.

### v1 source is removed in Slice 1

The Gin/S3/Redis implementation is deleted from `v2` in the first slice rather than kept behind a build tag, a feature flag, or a compatibility package. `main` keeps the v1 implementation until the final `v2` merge. v1 survives in the `version-0.1x` branch, its tags, and its releases, which remain buildable and are the recovery path for v0.1.x operators.

### The replatform ships as `v0.2.0`

The replatform is one release, `v0.2.0`, cut from `main` after `v2` merges and every slice gate passes. There is no v0.1-to-v0.2 dual-run, no parallel maintenance line, and no documentation version switcher until that release exists.
