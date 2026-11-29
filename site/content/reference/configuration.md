---
title: Configuration
weight: 10
---

United reads its configuration from the environment. Serve mode requires both secrets; offline commands accept them through flags instead. An environment variable set to an empty string is treated as unset, so its default applies.

## Environment variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `UNITED_MASTER_KEY` | required | Standard base64 of exactly 32 bytes. Wraps group data keys and authenticates the stored key sentinel. |
| `UNITED_MASTER_KEY_GENERATION` | `1` | Generation recorded by the startup key gate. Increase it when you perform a global rekey. |
| `UNITED_PB_ENCRYPTION` | required | Exactly 32 characters. Encrypts PocketBase `_params` at rest. Escrow it separately from `UNITED_MASTER_KEY`. |
| `UNITED_DATA_DIR` | `./pb_data` | PocketBase data directory. |
| `UNITED_LISTEN_ADDR` | `0.0.0.0:8090` | HTTP listen address used by `serve`. |
| `UNITED_MAX_STATE_SIZE` | `15000000` | Maximum plaintext state size in bytes. The upper bound is 536870912. |
| `UNITED_LOCK_LEASE_DURATION` | `35m` | Default state lock lease, between `5m` and `24h`. |
| `UNITED_ACTOR` | unset | Optional actor identity recorded for offline operations. |
| `TELEMETRY_ENABLED` | `false` | Enables OpenTelemetry export. Standard `OTEL_*` variables then select exporters and endpoints. |
| `LOG_LEVEL` | `info` | Operational log level (`debug`, `info`, `warn`, `error`). |

## Validation rules

Configuration is validated at startup, before the listener opens. A violation stops the process with an error that names the variable.

- `UNITED_MASTER_KEY` must decode to exactly 32 bytes and is required in serve mode.
- `UNITED_PB_ENCRYPTION` must be exactly 32 characters and is required in serve mode.
- `UNITED_MASTER_KEY_GENERATION` must be at least `1`.
- `UNITED_MAX_STATE_SIZE` must be between `1` and `536870912` bytes.
- `UNITED_LOCK_LEASE_DURATION` must parse as a Go duration between `5m` and `24h`.
- `LOG_LEVEL` must be one of the four levels above.

## Secret handling

`UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` are independent. The first wraps group keys and authenticates the key sentinel; the second encrypts PocketBase settings. Losing the PocketBase key makes settings unreadable; losing the master key makes state and the key sentinel unreadable. Back up both outside the PocketBase backup set.
