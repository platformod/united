---
title: Architecture
weight: 10
---

United is one process. An embedded [PocketBase](https://pocketbase.io/) owns the HTTP listener, `/api`, migrations, cron, backups, and the dashboard. United code owns the Terraform state contract, hooks, crons, crypto, and offline commands.

## Why one process

The replatform replaced three external dependencies at once: S3 for encrypted state, KMS for encryption, and Redis for locks. PocketBase already provides the pieces those services were standing in for — SQLite for metadata, file storage for state objects, request hooks for authorization, and cron for cleanup — so the deployment model collapses to one binary and one SQLite writer.

There is no clustering, no dual-run, and no compatibility shim. A second writer is not a supported configuration.

## Where the boundaries are

- PocketBase owns the listener and every `/api` route.
- United owns the Terraform routes, which are registered on PocketBase's router rather than exposed as collection endpoints.
- The domain packages (`config`, `apperr`, `telemetry`, `crypto`, and `state`) stay free of the PocketBase framework. Only the adapters import it. The single exception, recorded in [ADR 0002](https://github.com/platformod/united/blob/main/docs/adr/0002-replatform-amendments.md), lets `crypto` use PocketBase's pure-Go `tools/security` cipher.
- Publication is metadata-authoritative: SQLite records which encrypted state object is the current version, and file storage holds the bytes. Because the two are separate failure domains, a scheduled reconciliation deletes objects that no committed version references.

## How the replatform is sequenced

Slice 1 boots PocketBase, applies the domain schema, and serves `/api` only. Slice 2 adds the Terraform data plane: the `/state` routes, encryption of state documents, lock leases, and the end-to-end Terraform harness.

The v1 Gin/S3/Redis source is removed on `main` in Slice 1. It survives only in the `version-0.1x` branch, its tags, and its releases. The replatform ships as one `v0.2.0` release, so there is deliberately no version dropdown on this site yet.

## What this costs

- The dashboard and superuser API are operator surfaces, not tenant surfaces. Network isolation and TLS termination are the deployment's responsibility.
- SQLite means one writer: backups, restores, and key rotation are offline operations, not live migrations.
- Losing `UNITED_MASTER_KEY` makes retained state permanently unreadable. That is a deliberate failure mode, not a recoverable one.

The full decision record is in [ADR 0001](https://github.com/platformod/united/blob/main/docs/adr/0001-embed-pocketbase-in-process.md).
