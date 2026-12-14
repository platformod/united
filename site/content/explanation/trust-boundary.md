---
title: Trust boundary
weight: 20
---

United trusts PocketBase superusers. A superuser is an operator role, not a tenant role: it can change records, settings, and the audit trail directly. United therefore does not try to contain a superuser in application code. This page states what that means, so an operator does not mistake a validator or a collection rule for a security control.

## Superusers bypass rules and record hooks

A superuser is not subject to any collection rule. The superuser-only routes also bypass the record lifecycle entirely: `/api/sql` executes SQL, impersonation issues a token for another user, collection truncate and import replace records in bulk, and backup upload and restore replace the data directory. No United hook sees those writes.

An ordinary collection request made by a superuser still passes the model validators, because validators run on every save path. That is data correctness, not containment: the same superuser can use SQL or an import to skip them.

## The audit guarantee stops at superusers

United writes an audit event for each domain change it performs, in the same transaction as the change. Audit records are append-only for anonymous, member, owner, and service principals: United exposes no update or delete path to them.

The guarantee does not extend to a superuser. Audit rows are ordinary records; a superuser can edit or delete them, and PocketBase-native actions are outside the catalog entirely:

- settings changes, including SMTP, backups, and the superuser IP allowlist;
- `/api/sql` statements;
- collection truncate and import;
- backup upload and restore;
- log retention and truncation.

If you need a tamper-evident record, ship audit and operational logs to an append-only store that the United host cannot rewrite. Treat the local audit table as operational history, not as evidence against an operator with superuser access.

## Validators and hidden fields are not containment

Validators exist to keep data correct and to catch accidents on every save path. A validator that rejects an invalid state transition is useful because it stops a bug. It is not a boundary against someone who can run SQL.

Hidden fields shape a response; they do not protect a value. ADR 0002 records this directly: the intent flags are ordinary, visible booleans, stripped by `OnRecordEnrich` after the save so they never appear in a response. A hidden field would not have contained a superuser either, because PocketBase removes hidden fields from non-superuser request data before the request hook runs.

Do not add a rule, validator, or hidden field as a superuser control. If a control must hold against a superuser, it belongs in deployment isolation, credentials, and backups.

## Direct file downloads are denied for everyone

One global guard is deliberately absolute: PocketBase's file route denies every direct download with `403`, for every principal including a superuser. The `OnFileDownloadRequest` handler replaces the framework action and never calls `e.Next()`. State bytes leave only through the Terraform routes:

- `/state/{group}/{name}` for the data plane;
- `/download/{group}/{name}/{version}` for an owner download.

This is a correctness rule, not a trust boundary. It keeps state and credential files from leaking through a generic collection endpoint, and it makes the state routes the only path with the audit and lock checks. The same guard is why the dashboard cannot render avatars or other uploaded images: those are served by `/api/files/...` too. That cosmetic loss is the accepted cost of one unconditional denial.

## What the deployment must provide

Because the application does not contain a superuser, the operator does:

- superuser access is for setup and backup only, never routine administration;
- the dashboard and superuser API are reachable only over TLS behind an isolated edge;
- the superuser IP allowlist is set in production;
- the backup artifact is configured, paired with the escrowed keys, and restored in a drill;
- credential attempts are rate limited at the edge.

[Harden a deployment](/how-to/harden-deployment/) gives the steps. [Configuration](/reference/configuration/) lists every setting.

## The trade-off

The alternative was a deny list and guards that pretend to contain a trusted role. It would add routes and checks that a superuser can bypass, and it would make the documentation claim a boundary the code cannot keep. United documents the trust instead: a stolen superuser session or a compromised host is full control, and recovery is a restore from the backup artifact, not an application undo.
