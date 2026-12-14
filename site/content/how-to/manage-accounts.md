---
title: Manage accounts
weight: 30
---

This guide covers the user account lifecycle: guest registration, deactivation, reactivation, deletion, and exceptional owner recovery. It assumes the server is running and you can reach the tenant `/api` routes. For SMTP and deployment controls, see [Harden a deployment](/how-to/harden-deployment/).

## Register an account

Guest registration is open at `POST /api/collections/users/records` with an email address and password. The request creates an unverified record with `disabled=false`. It never creates a group, a membership, or an invitation.

```bash
curl -sS -X POST http://localhost:8090/api/collections/users/records \
  -H 'Content-Type: application/json' \
  -d '{"email":"new@example.com","password":"a-long-password","passwordConfirm":"a-long-password"}'
```

A new account cannot sign in until it completes verification because the `users` authentication rule requires `verified = true`. The server sends the verification email after the record is committed, using the `senderName` and `senderAddress` from `app.Settings().Meta`. Configure SMTP and a real sender before you rely on registration; delivery failure is logged and does not fail the registration.

If verification email cannot be delivered, a superuser may mark the account verified with a patch of `{"verified":true}`. Only a superuser can set `verified`; a self-update cannot, so a user cannot skip verification.

Open registration's abuse control is external. Rate-limit registration and the `auth-*` routes at the edge proxy, and enable PocketBase's built-in limiter for `/api`, which ships disabled. See [Harden a deployment](/how-to/harden-deployment/).

## Change your own password

A self-service password change is authenticated by the request's bearer token, so it does not require the old password. Send a patch with only the new password:

```bash
curl -sS -X PATCH http://localhost:8090/api/collections/users/records/USER_ID \
  -H "Authorization: $USER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"password":"a-new-long-password"}'
```

The change writes `user_password_changed`. Deactivation and reactivation remain separate intents: `disabled` must be submitted alone.

## Recover a lost group credential

Creating a group returns its Terraform credential secret once, in the `X-United-Credential` response header. The secret is never stored in readable form and cannot be fetched again. If the header is lost, rotate the credential immediately with the write-only `rotate_credential` intent:

```bash
curl -sS -X PATCH http://localhost:8090/api/collections/terraform_credentials/records/CREDENTIAL_ID \
  -H "Authorization: $OWNER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"rotate_credential":true}'
```

The new secret appears once in the same response header. Store it in the client's secret manager before the response is discarded.

## Deactivate an account

A user may deactivate their own account, and a superuser may deactivate any account. Send a patch with `disabled` set to `true`.

```bash
curl -sS -X PATCH http://localhost:8090/api/collections/users/records/USER_ID \
  -H "Authorization: $USER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"disabled":true}'
```

Deactivation sets `disabled=true` and rotates the account's token key in one transaction. Every session that was issued before the change fails immediately, including `POST /api/collections/users/auth-refresh`. A later password login fails with `401`. Memberships and pending group invitations are preserved, so reactivating the account restores its access without re-inviting it.

The response never includes a password, a password hash, or a token.

## Reactivate an account

Only a superuser may reactivate. Send the same patch with `disabled` set to `false` and a superuser token. The account can sign in again once it is active and verified.

A self-service reactivation is rejected, so a compromised or misused account cannot clear its own disabled flag.

## Delete an account

A user may delete their own account, and a superuser may delete any account.

```bash
curl -sS -X DELETE http://localhost:8090/api/collections/users/records/USER_ID \
  -H "Authorization: $USER_TOKEN"
```

Deletion removes the user record, every group membership, and every pending invitation. The audit trail keeps a `user_deleted` event after the row is gone.

## Respect the final-owner rule

A deactivation or deletion is rejected with `409` when it would leave an active or pending-retirement group without a non-disabled owner. A disabled co-owner does not count as an active owner.

To remove the last owner, first promote or add another active owner. A suspended group is exempt because it can be repaired through exceptional recovery.

## Recover an owner while a group is suspended

If a group loses its last owner, a superuser can restore ownership only while the group is suspended. The recovery path promotes an existing member or adds an existing user as `owner`:

```bash
# Promote an existing member to owner.
curl -sS -X PATCH http://localhost:8090/api/collections/group_memberships/records/MEMBERSHIP_ID \
  -H "Authorization: $SUPERUSER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"role":"owner"}'

# Add an existing user as owner.
curl -sS -X POST http://localhost:8090/api/collections/group_memberships/records \
  -H "Authorization: $SUPERUSER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"group":"GROUP_ID","user":"USER_ID","role":"owner"}'
```

Both requests write `owner_recovered` with the operator as the actor, not `membership_role_changed`. Recovery on an active group returns `409`; reactivate the group only after ownership is restored.

Runbook: if a group was reactivated after losing its owner, suspend it again with a superuser PATCH of `{"status":"suspended"}`, recover an owner with one of the requests above, then reactivate it. Ownership cannot be recovered while the group is active.

## Read the audit trail

Every lifecycle transition writes one audit event in the same transaction as the change:

| Action | Event |
| --- | --- |
| Deactivation | `user_deactivated` |
| Reactivation | `user_reactivated` |
| Password change | `user_password_changed` |
| Verification change | `user_verified_changed` |
| Deletion | `user_deleted` |
| Exceptional recovery | `owner_recovered` |

Events carry the actor and a subject: the user for account events, and the group for `owner_recovered` with the recovered user in `details.user_id`. They never include a password, a password hash, a token key, or an email address in the details.
