---
title: Configuration
weight: 10
---

United reads its configuration from the environment. Serve mode requires both secrets; offline commands accept them through flags instead. Defaults apply only when a variable is unset.

## Environment variables

| Variable | Default | Bounds | Purpose |
| --- | --- | --- | --- |
| `UNITED_MASTER_KEY` | required in serve mode | Standard base64 of exactly 32 bytes | Wraps group data keys and authenticates the stored key sentinel. |
| `UNITED_MASTER_KEY_GENERATION` | `1` | Integer of at least `1` | Generation recorded by the startup key gate. Increase it when you perform a global rekey. |
| `UNITED_PB_ENCRYPTION` | required in serve mode | Exactly 32 characters | Encrypts PocketBase `_params` at rest. Escrow it separately from `UNITED_MASTER_KEY`. |
| `UNITED_MAX_STATE_SIZE` | `15000000` | `1` to `536870912` bytes | Maximum plaintext state size in bytes. |
| `UNITED_DATA_DIR` | `./pb_data` | Non-empty path | PocketBase data directory. |
| `UNITED_LISTEN_ADDR` | `0.0.0.0:8090` | Non-empty `host:port` | HTTP listen address used by `serve`. |
| `UNITED_LOCK_LEASE_DURATION` | `35m` | Go duration from `5m` to `24h` | Default state lock lease. |
| `TELEMETRY_ENABLED` | `false` | `true` or `false` | Enables OpenTelemetry export. Standard `OTEL_*` variables then select exporters and endpoints. |
| `UNITED_ACTOR` | unset | Free-form string; optional | Actor identity recorded for offline operations. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, or `error` | Operational log level. |

## Validation rules

Configuration is validated at startup, before the listener opens. A violation stops the process with an error that names the variable.

- `UNITED_MASTER_KEY` must decode to exactly 32 bytes and is required in serve mode.
- `UNITED_PB_ENCRYPTION` must be exactly 32 characters and is required in serve mode.
- `UNITED_MASTER_KEY_GENERATION` must be at least `1`.
- `UNITED_MAX_STATE_SIZE` must be between `1` and `536870912` bytes.
- `UNITED_LOCK_LEASE_DURATION` must parse as a Go duration between `5m` and `24h`.
- `UNITED_DATA_DIR` must be non-empty.
- `UNITED_LISTEN_ADDR` must be non-empty and is passed to the listener as a `host:port` address.
- `LOG_LEVEL` must be one of the four levels above.

## Secret handling

`UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` are independent secrets:

- `UNITED_MASTER_KEY` is standard base64 of exactly 32 bytes. It wraps group data keys and authenticates the key sentinel. It comes from the environment only, with no file fallback.
- `UNITED_PB_ENCRYPTION` is exactly 32 characters, is required in serve mode, and encrypts PocketBase settings.
- Escrow the two separately. A single escrow combines them and defeats the separation.
- Back up both outside the PocketBase backup set; neither key is stored inside a PocketBase backup or a filesystem snapshot of the data directory.

Losing the PocketBase key makes settings unreadable. Losing the master key makes state and the key sentinel unreadable.
