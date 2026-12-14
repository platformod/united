---
title: Harden a deployment
weight: 20
---

This guide hardens a Linux deployment of United around the PocketBase superuser. It assumes the binary, a data directory, and a TLS-terminating reverse proxy are already in place. For a development server, see [Run United locally](/how-to/run-locally/).

The premise is the [trust boundary](/explanation/trust-boundary/): a superuser bypasses collection rules and record hooks, so network isolation, credentials, and backups are the controls, not application validators.

## Keep superuser access for setup and backup

Use a superuser only to apply schema changes, configure settings, manage the superuser IP allowlist, and create or restore backups. Do not use it for routine administration: tenant and group work belongs to owners through the collection API, and every superuser session is a full-control session.

- One superuser account per operator, not a shared account.
- No superuser credentials in CI, Terraform, Atlantis, or the tenant UI.
- Sign out of the dashboard when the setup or backup task is done.

## Put the operator surfaces behind an isolated edge

United has one HTTP listener. Do not expose it directly. Set `UNITED_LISTEN_ADDR` to a loopback or private address, for example `127.0.0.1:8090` or `10.0.1.10:8090`, and terminate TLS at the edge.

Run two edge paths to the same listener:

- The public edge publishes the tenant data plane: `/state/*`, `/download/*`, and the tenant-facing `/api/collections/*` routes. It rejects `/_` and everything under `/api/settings`, `/api/backups`, `/api/sql`, and `/api/logs`.
- The isolated admin edge accepts only the operator network: a VPN, an mTLS client certificate, or an allowlisted source address. It serves the dashboard at `/_` and the superuser API over TLS.

The superuser API shares `/api/collections/*` with tenant traffic, so a path rule alone cannot separate a superuser record request from a tenant record request. Restrict the admin edge by source network, and never give a superuser token to a client that reaches the public edge. The dashboard and superuser API must not be reachable from the public internet at all.

## Set the superuser IP allowlist

PocketBase applies the `superuserIPs` setting to superuser authentication. Set it in production to the admin edge addresses and operator networks, and record the recovery command in your runbook.

Run the command on the host, with the same environment file that `serve` uses. The command reads and writes encrypted settings, so it needs `UNITED_PB_ENCRYPTION`. It does not start the HTTP server.

```bash
set -a
. /etc/united/united.env
set +a

/usr/local/bin/united superuser ips 203.0.113.10 10.20.0.0/24
```

The arguments are individual IP addresses or CIDR subnets, separated by spaces. The command saves the list and prints it. Verify that an allowed address can open the dashboard, and that an address outside the list gets `403` on a superuser route.

Record the recovery command for a lockout:

```bash
set -a
. /etc/united/united.env
set +a

/usr/local/bin/united superuser ips 203.0.113.20
```

Run it from the host console when a changed edge address locks every operator out, then add the rest of the admin networks back. `united superuser ips` with no arguments clears the allowlist entirely and leaves the dashboard open to any source that can reach the listener. Use the empty form only during a deliberate reset, and set the list again immediately.

## Require SMTP for registration verification

Registration verification depends on email delivery. The account lifecycle sets the `users` authentication rule to require `verified = true`, so an account cannot sign in until its verification email is completed, and a deployment with registration enabled must have working SMTP.

Configure SMTP through PocketBase `_params`, in the dashboard's mail settings or with `PATCH /api/settings`. Supply the host, port, TLS mode, authentication method, username, and password. The sender identity comes from `app.Settings().Meta`, which resolves the `senderName` and `senderAddress` used for authentication and system email. Use a real mailbox on a domain with SPF and DKIM configured.

The SMTP password is part of `_params` and is encrypted at rest by `UNITED_PB_ENCRYPTION`, together with each auth collection's signing key. Losing that key makes settings unreadable, so escrow it outside the backup set.

Complete one registration from a clean browser after the change. If mail delivery is broken, close registration or have a superuser verify accounts manually; do not leave an open registration form that cannot finish.

## Rate limit credential attempts at the edge

PocketBase's built-in limiter covers `/api` only. It does not see the custom `/state/*` routes. In v0.40.3 it is disabled by default, so enable it in PocketBase settings and leave it enabled:

- Built-in rules apply to `/api`, including the authentication actions and general API traffic. Keep them enabled for every tenant route.
- The edge must cover `/state/*` and the auth routes below, because the built-in limiter does not apply to custom routes and cannot express a per-tenant credential budget.

Add edge rules for:

- `/state/*`: limit authentication attempts per source IP, including responses that end in `401`. Terraform retries, so return `429` with `Retry-After` instead of a slow failure. A starting budget is 10 requests per minute per IP with a small burst; raise it for a shared Atlantis egress only after measuring normal traffic.
- `/api/collections/users/auth-*`: limit per source IP across registration verification, password authentication, OTP, OAuth2, and refresh. A starting budget is 10 attempts per minute for password and OTP, with a higher ceiling for refresh; a shared NAT or corporate proxy needs a larger budget.

Do not put the rate-limit budget in United itself. The edge is the only place that sees the client IP and can enforce a limit before a request reaches the custom routes.

## Run one process under systemd

One United process owns one data directory. Do not run replicas, a second writer, or a rolling deployment against the same data directory.

```ini
[Unit]
Description=United Terraform HTTP backend
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=united
Group=united
WorkingDirectory=/var/lib/united
EnvironmentFile=/etc/united/united.env
Environment=UNITED_LISTEN_ADDR=127.0.0.1:8090
Environment=GOMEMLIMIT=1536MiB
LimitNOFILE=65535
ExecStart=/usr/local/bin/united serve
Restart=on-failure
RestartSec=5s
TimeoutStopSec=30s
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/united
UMask=0077

[Install]
WantedBy=multi-user.target
```

`/etc/united/united.env` holds `UNITED_MASTER_KEY`, `UNITED_PB_ENCRYPTION`, and the rest of the configuration. Make it mode `0600`, owned by root, and keep it out of source control and out of the backup artifact.

`LimitNOFILE=65535` gives SQLite and concurrent state transfers room for file descriptors.

`GOMEMLIMIT` is a soft heap limit, not a hard container limit. Set it below the host or cgroup limit and leave room for SQLite's page cache and file buffers. `1536MiB` suits a 2 GiB host; monitor resident memory and lower it if the host also runs the edge proxy.

## Keep SQLite on local storage

United is a single-writer service. The database and state files must live on one host:

- One process, one writer. A second `united` process against the same data directory is unsupported, even for a read-only copy.
- No network filesystem. NFS, SMB, CIFS, and some overlay or container volumes break SQLite locking and WAL assumptions. Use a local SSD with a normal Linux filesystem.
- WAL is enabled by PocketBase's connection string, together with `synchronous=NORMAL` and a 10-second busy timeout. Leave those pragmas in place.
- Back up with one of the two artifacts below. Neither key is inside the artifact; restore needs the escrowed `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION`.

For the built-in zip backup, create it from the dashboard or the superuser backup API, or let the `backups.cron` setting create it. PocketBase snapshots `data.db` with `VACUUM INTO`, includes `storage/`, and writes the zip under `pb_data/backups`. The server stays live. Copy each artifact off the host and off the same disk; a backup stored only beside the data directory does not survive a lost volume.

For an external point-in-time snapshot, quiesce the writer first:

```bash
sudo systemctl stop united
sudo tar -C /var/lib -czf /backup/united-$(date +%Y%m%dT%H%M%S).tar.gz united
sudo systemctl start united
```

Snapshot `data.db`, `auxiliary.db`, and `storage/` at the same point in time. Copying `data.db` while the process is running can miss WAL content and leave state metadata newer than the state bytes. Test the restore into a disposable host, start it with the escrowed keys, and run the Terraform harness against it before you rely on the artifact.

## Read the integrity scan results

The daily integrity scan checks at most 100 active states per run and rotates through the rest. On a deployment with more than 100 active states, a `partial` outcome is expected during the daily rotation and does not by itself indicate corruption. A `missing` failure that coincides with a purge is benign: the purge removed the version between candidate selection and the file read.

## Expose the credential header through CORS

Creating or rotating a Terraform credential returns the one-time secret in the `X-United-Credential` response header. A browser cannot read a non-safelisted response header unless the deployment's CORS configuration exposes it.

If a browser client creates or rotates credentials, add the header at the edge:

```text
Access-Control-Expose-Headers: X-United-Credential
```

Apply it to the responses that carry the header, allow the tenant UI origin explicitly rather than `*` when the client sends credentials, and allow `Authorization` and `Content-Type` in preflight requests. Read the secret once and store it in the client's secret manager; never write it to browser storage, application logs, or a support ticket.

## Recover from superuser misuse with a restore

A superuser can change settings, run SQL, replace collections, and edit the audit rows. There is no in-application undo. Treat a suspected compromise or a destructive mistake as a restore event:

1. Stop the service with `systemctl stop united`.
2. Preserve the current data directory and logs for investigation. They are evidence only if you also have an external copy the host cannot rewrite.
3. Restore the newest backup artifact that this deployment configured: the built-in PocketBase zip, or the external point-in-time snapshot. Use the database and state files from the same artifact.
4. Start the server with the escrowed `UNITED_MASTER_KEY` and `UNITED_PB_ENCRYPTION`.
5. Reset the superuser password, set the superuser IP allowlist, and rotate tenant credentials that may have been exposed.

Recovery is a restore of the configured backup artifact, not a replay of audit rows and not a selective undo through the API.
