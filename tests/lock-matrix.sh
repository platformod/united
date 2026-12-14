#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
#
# Lock and method contract matrix. It drives the running server with curl using
# only the seeded Terraform credential and state names. The superuser API is
# used for one read-only query: lock_expires_at, which proves a same-ID replay
# neither changes the payload nor extends the lease. When the superuser
# credential is absent, only that expiry assertion is skipped, with a log line.

set -euo pipefail

BASE_URL="${BASE_URL:?BASE_URL is required}"
GROUP_ID="${MATRIX_GROUP_ID:?MATRIX_GROUP_ID is required}"
STATE_NAME="${LOCK_MATRIX_STATE:-lock-matrix}"
SIZE_STATE_NAME="${SIZE_LIMIT_STATE:-size-limit}"

: "${TF_HTTP_USERNAME:?TF_HTTP_USERNAME is required}"
: "${TF_HTTP_PASSWORD:?TF_HTTP_PASSWORD is required}"

# The expiry assertion needs a superuser. An external server without one still
# runs every other check.
SUPERUSER_CHECK=1
if [ -z "${MATRIX_SUPERUSER_EMAIL:-}" ] || [ -z "${MATRIX_SUPERUSER_PASSWORD:-}" ]; then
	SUPERUSER_CHECK=0
fi

STATE_URL="$BASE_URL/state/$GROUP_ID/$STATE_NAME"
SIZE_URL="$BASE_URL/state/$GROUP_ID/$SIZE_STATE_NAME"
AUTH=(-u "$TF_HTTP_USERNAME:$TF_HTTP_PASSWORD")

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/united-lock-matrix.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}
pass() { printf 'ok: %s\n' "$*"; }

# request METHOD URL BODY_FILE OUTPUT_FILE prints the HTTP status code.
request() {
	local method="$1" url="$2" body="$3" out="$4"
	local args=(-sS -o "$out" -w '%{http_code}' -X "$method" "${AUTH[@]}")

	if [ -n "$body" ]; then
		args+=(-H 'Content-Type: application/json' --data-binary "@$body")
	fi

	curl "${args[@]}" "$url"
}

expect_status() {
	local want="$1" got="$2" what="$3"

	[ "$got" = "$want" ] || fail "$what returned $got, want $want"
}

# superuser_token authenticates through PocketBase's superuser API.
superuser_token() {
	curl -sS -X POST \
		-H 'Content-Type: application/json' \
		--data "{\"identity\":\"$MATRIX_SUPERUSER_EMAIL\",\"password\":\"$MATRIX_SUPERUSER_PASSWORD\"}" \
		"$BASE_URL/api/collections/_superusers/auth-with-password" |
		jq -er '.token'
}

# lock_expiry returns the stored lease expiry through the superuser API.
lock_expiry() {
	local token="$1"

	curl -sS -H "Authorization: $token" --get \
		--data-urlencode "filter=(group='$GROUP_ID' && name='$STATE_NAME')" \
		"$BASE_URL/api/collections/logical_states/records" |
		jq -er '.items[0].lock_expires_at'
}

lock_payload() {
	local id="$1" operation="$2" info="$3" out="$4"

	printf '{"ID":"%s","Operation":"%s","Version":"1.0.0","Created":"%s","Info":"%s","Path":"","Who":""}' \
		"$id" "$operation" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$info" >"$out"
}

acquire() {
	local id="$1" operation="$2" info="$3" out="$4" status
	lock_payload "$id" "$operation" "$info" "$out"
	status="$(request LOCK "$STATE_URL" "$out" "$TMP_DIR/lock.body")"
	expect_status 200 "$status" "LOCK $operation"
}

unlock() {
	local id="$1" out="$2" status
	printf '{"ID":"%s"}' "$id" >"$out"
	status="$(request UNLOCK "$STATE_URL" "$out" "$TMP_DIR/unlock.body")"
	expect_status 200 "$status" "UNLOCK $id"
}

MATRIX_LOCK_ID="matrix-lock-id"
OTHER_LOCK_ID="matrix-other-id"

# 1. A fresh acquire succeeds.
acquire "$MATRIX_LOCK_ID" "operation" "" "$TMP_DIR/payload-1.json"
pass "acquire returns 200"

if [ "$SUPERUSER_CHECK" -eq 1 ]; then
	superuser="$(superuser_token)"
	expiry_before="$(lock_expiry "$superuser")"
	[ -n "$expiry_before" ] || fail "superuser API returned an empty lock_expires_at"
fi

# 2. A same-ID replay succeeds and changes neither payload nor expiry. The
# replay deliberately carries different content so a stored-payload change would
# show up in step 3.
lock_payload "$MATRIX_LOCK_ID" "operation" "replayed" "$TMP_DIR/payload-replay.json"
replay_status="$(request LOCK "$STATE_URL" "$TMP_DIR/payload-replay.json" "$TMP_DIR/replay.body")"
expect_status 200 "$replay_status" "same-ID LOCK replay"

if [ "$SUPERUSER_CHECK" -eq 1 ]; then
	expiry_after="$(lock_expiry "$superuser")"
	[ "$expiry_before" = "$expiry_after" ] ||
		fail "same-ID replay changed lock_expires_at ($expiry_before -> $expiry_after)"
	pass "same-ID replay returns 200 with an unchanged expiry"
else
	printf 'skip: same-ID replay expiry assertion (no MATRIX_SUPERUSER_EMAIL/MATRIX_SUPERUSER_PASSWORD)\n'
fi

# 3. A different live ID is contended with the exact stored payload. The stored
# payload must still be the first one, not the replay body.
lock_payload "$OTHER_LOCK_ID" "operation" "" "$TMP_DIR/payload-other.json"
contend_status="$(request LOCK "$STATE_URL" "$TMP_DIR/payload-other.json" "$TMP_DIR/contend.body")"
expect_status 423 "$contend_status" "different-ID LOCK"
cmp "$TMP_DIR/payload-1.json" "$TMP_DIR/contend.body" ||
	fail "423 body does not match the exact stored lock payload"
pass "different live ID returns 423 with the exact stored payload"

# 4. An UNLOCK with a non-matching ID is a 409 that never echoes the payload.
printf '{"ID":"%s"}' "$OTHER_LOCK_ID" >"$TMP_DIR/unlock-wrong.json"
mismatch_status="$(request UNLOCK "$STATE_URL" "$TMP_DIR/unlock-wrong.json" "$TMP_DIR/unlock-wrong.body")"
expect_status 409 "$mismatch_status" "non-matching UNLOCK"

if grep -qF "$MATRIX_LOCK_ID" "$TMP_DIR/unlock-wrong.body" ||
	grep -qF '"Operation"' "$TMP_DIR/unlock-wrong.body"; then
	fail "409 UNLOCK response echoed the stored lock payload"
fi
pass "non-matching UNLOCK returns 409 without the lock payload"

# 5. The matching UNLOCK succeeds.
unlock "$MATRIX_LOCK_ID" "$TMP_DIR/unlock-match.json"
pass "matching UNLOCK returns 200"

# 5b. UNLOCK on an absent lease is a successful no-op (LockNotFound recovery).
unlock "$MATRIX_LOCK_ID" "$TMP_DIR/unlock-absent.json"
pass "UNLOCK with no live lease returns 200"

# 6. Both migration operations are accepted.
for operation in "migration source state" "migration destination state"; do
	id="matrix-$(printf '%s' "$operation" | tr ' ' '-')"
	acquire "$id" "$operation" "" "$TMP_DIR/payload-$id.json"
	unlock "$id" "$TMP_DIR/unlock-$id.json"
	pass "LOCK/UNLOCK accepts operation \"$operation\""
done

# 7. An empty UNLOCK body is a 400.
: >"$TMP_DIR/empty.json"
empty_status="$(request UNLOCK "$STATE_URL" "$TMP_DIR/empty.json" "$TMP_DIR/empty.body")"
expect_status 400 "$empty_status" "empty-body UNLOCK"
pass "empty-body UNLOCK returns 400"

# 8. Every method outside the contract is a 405 with the full Allow header.
check_method() {
	local method="$1" status header allow

	header="$TMP_DIR/method-$method.headers"

	if [ "$method" = "HEAD" ]; then
		status="$(curl -sS -I -o /dev/null -D "$header" -w '%{http_code}' \
			"${AUTH[@]}" "$STATE_URL")"
	else
		status="$(curl -sS -o /dev/null -D "$header" -w '%{http_code}' -X "$method" \
			"${AUTH[@]}" "$STATE_URL")"
	fi

	expect_status 405 "$status" "$method"

	allow="$(tr -d '\r' <"$header" | awk 'tolower($1) == "allow:" { sub(/^[^:]*: */, ""); print }')"
	[ "$allow" = "GET, POST, PUT, DELETE, LOCK, UNLOCK" ] ||
		fail "$method Allow header = \"$allow\", want the full contract"
}

for method in PATCH HEAD OPTIONS; do
	check_method "$method"
	pass "$method returns 405 with the full Allow header"
done

# 9. The 15,000,000-byte state limit is accepted at the limit and rejected one
# byte over.
SIZE_LIMIT=15000000
AT_LIMIT="$TMP_DIR/at-limit.bin"
OVER_LIMIT="$TMP_DIR/over-limit.bin"

LC_ALL=C head -c "$SIZE_LIMIT" /dev/zero | tr '\0' 'a' >"$AT_LIMIT"
LC_ALL=C head -c "$((SIZE_LIMIT + 1))" /dev/zero | tr '\0' 'a' >"$OVER_LIMIT"

at_status="$(curl -sS -o "$TMP_DIR/at-limit.body" -w '%{http_code}' \
	--max-time 120 -X POST "${AUTH[@]}" \
	-H 'Content-Type: application/json' --data-binary "@$AT_LIMIT" "$SIZE_URL")"
expect_status 200 "$at_status" "POST at the size limit"
pass "POST of $SIZE_LIMIT bytes returns 200"

over_status="$(curl -sS -o "$TMP_DIR/over-limit.body" -w '%{http_code}' \
	--max-time 120 -X POST "${AUTH[@]}" \
	-H 'Content-Type: application/json' --data-binary "@$OVER_LIMIT" "$SIZE_URL")"
expect_status 413 "$over_status" "POST one byte over the size limit"
pass "POST of $((SIZE_LIMIT + 1)) bytes returns 413"

printf '\nlock matrix passed\n'
