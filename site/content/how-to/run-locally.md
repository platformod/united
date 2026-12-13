---
title: Run United locally
weight: 10
---

This guide builds the `united` binary and runs it with generated development secrets. It needs mise, Go (installed by mise), and no cloud account.

## Install the toolchain

```bash
mise install
mise run build
```

The build writes `dist/united`.

## Start the server with development secrets

```bash
make run
```

`make run` starts Air, which rebuilds and restarts `./dist/united serve` on every Go change. It generates a fresh `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION` each time it starts.

The server listens on `0.0.0.0:8090` by default and stores its data in `pb_data/`. Check it is up:

```bash
curl -i http://localhost:8090/api/health
```

A healthy process returns `200` with a JSON body of `{"message":"API is healthy.","code":200,"data":{}}`.

## Run an already-built binary

```bash
UNITED_MASTER_KEY="$(openssl rand -base64 32)" \
UNITED_PB_ENCRYPTION="$(openssl rand -hex 16)" \
./dist/united serve
```

Both values must stay stable for the lifetime of the data directory. `UNITED_MASTER_KEY` must decode to exactly 32 bytes and `UNITED_PB_ENCRYPTION` must be exactly 32 characters.

## Reset a local database

The startup key gate refuses a database whose stored sentinel does not match the configured master key. If you change either secret, remove the data directory and start again:

```bash
rm -rf pb_data
make run
```

## Run PocketBase commands

The same binary exposes PocketBase's administrative commands. They do not start the HTTP server or telemetry export.

```bash
./dist/united migrate create "add a collection"
./dist/united migrate collections
./dist/united superuser upsert you@example.com 'a long password'
./dist/united superuser ips
```
