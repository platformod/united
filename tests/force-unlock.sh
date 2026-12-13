#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
#
# Force-unlock contract check. Terraform and OpenTofu differ in how
# `force-unlock` treats the supplied lock ID against the HTTP backend, so this
# script records the observed behavior and asserts the expectation encoded per
# client below. A contract change shows up as a failure, not a weaker check.

set -euo pipefail

TF="${TF:-terraform}"
BASE_URL="${BASE_URL:?BASE_URL is required}"
GROUP_ID="${MATRIX_GROUP_ID:?MATRIX_GROUP_ID is required}"
STATE_NAME="${FORCE_UNLOCK_STATE:-force-unlock}"
WORK_DIR="${WORK_DIR:?WORK_DIR is required}"

: "${TF_HTTP_USERNAME:?TF_HTTP_USERNAME is required}"
: "${TF_HTTP_PASSWORD:?TF_HTTP_PASSWORD is required}"

STATE_URL="$BASE_URL/state/$GROUP_ID/$STATE_NAME"
AUTH=(-u "$TF_HTTP_USERNAME:$TF_HTTP_PASSWORD")
DIR="$WORK_DIR/force-unlock"

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}
pass() { printf 'ok: %s\n' "$*"; }

acquire_status() {
	local id="$1" payload="$WORK_DIR/force-unlock-payload.json" status
	printf '{"ID":"%s","Operation":"operation","Version":"1.0.0","Created":"%s","Info":"","Path":"","Who":""}' \
		"$id" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$payload"
	status="$(curl -sS -o /dev/null -w '%{http_code}' -X LOCK "${AUTH[@]}" \
		-H 'Content-Type: application/json' --data-binary "@$payload" "$STATE_URL")"
	printf '%s' "$status"
}

unlock_status() {
	local id="$1" payload="$WORK_DIR/force-unlock-unlock.json" status
	printf '{"ID":"%s"}' "$id" >"$payload"
	status="$(curl -sS -o /dev/null -w '%{http_code}' -X UNLOCK "${AUTH[@]}" \
		-H 'Content-Type: application/json' --data-binary "@$payload" "$STATE_URL")"
	printf '%s' "$status"
}

cat >"$WORK_DIR/force-unlock-backend.hcl" <<EOF
address        = "$STATE_URL"
lock_address   = "$STATE_URL"
unlock_address = "$STATE_URL"
EOF

mkdir -p "$DIR"
printf 'terraform {\n  backend "http" {}\n}\n' >"$DIR/backend.tf"

(
	cd "$DIR"
	"$TF" init -input=false -no-color -backend-config="$WORK_DIR/force-unlock-backend.hcl"

	good_id="force-unlock-holder"
	wrong_id="force-unlock-wrong"

	[ "$(acquire_status "$good_id")" = "200" ] || fail "setup LOCK did not return 200"

	client_version="$("$TF" version | head -n 1)"
	client="terraform"
	case "$(basename "$TF")" in
	tofu*) client="opentofu" ;;
	esac

	set +e
	wrong_output="$("$TF" force-unlock -force "$wrong_id" 2>&1)"
	wrong_code=$?
	set -e

	printf 'client=%s version=%s wrong-id-exit=%d\n' "$client" "$client_version" "$wrong_code"

	case "$client" in
	terraform)
		# Upstream Terraform's HTTP client ignores the supplied force-unlock ID
		# and re-sends its cached lock info, which is empty in this path. Both
		# the wrong and the matching ID therefore fail with a 400 and the live
		# lease stays held. See internal/backend/remote-state/http/client.go
		# Unlock in hashicorp/terraform v1.17.2.
		[ "$wrong_code" -ne 0 ] || fail "terraform force-unlock with a wrong ID succeeded"
		case "$wrong_output" in
		*"400"*) ;;
		*) fail "terraform force-unlock did not report the expected empty-body 400" ;;
		esac

		set +e
		right_output="$("$TF" force-unlock -force "$good_id" 2>&1)"
		right_code=$?
		set -e

		printf 'client=%s version=%s correct-id-exit=%d\n' "$client" "$client_version" "$right_code"

		[ "$right_code" -ne 0 ] || fail "terraform force-unlock with the matching ID succeeded"
		case "$right_output" in
		*"400"*) ;;
		*) fail "terraform force-unlock with the matching ID did not report a 400" ;;
		esac

		[ "$(acquire_status "force-unlock-probe")" = "423" ] ||
			fail "the lease was released by terraform force-unlock"

		# No client release happened, so clear the lease over the wire.
		[ "$(unlock_status "$good_id")" = "200" ] || fail "cleanup UNLOCK failed"
		;;
	opentofu)
		# OpenTofu sends the supplied ID. A wrong ID is a 409 and keeps the
		# lease; the matching ID is a 200 and releases it.
		[ "$wrong_code" -ne 0 ] || fail "opentofu force-unlock with a wrong ID succeeded"
		case "$wrong_output" in
		*"409"*) ;;
		*) fail "opentofu force-unlock with a wrong ID did not report a 409" ;;
		esac

		[ "$(acquire_status "force-unlock-probe")" = "423" ] ||
			fail "the lease was released by a wrong-ID force-unlock"

		set +e
		right_output="$("$TF" force-unlock -force "$good_id" 2>&1)"
		right_code=$?
		set -e

		printf 'client=%s version=%s correct-id-exit=%d\n' "$client" "$client_version" "$right_code"

		[ "$right_code" -eq 0 ] || fail "opentofu force-unlock with the matching ID failed"
		;;
	*)
		fail "unknown client $client"
		;;
	esac

	[ "$(acquire_status "force-unlock-after")" = "200" ] ||
		fail "the lease was not released"
	[ "$(unlock_status "force-unlock-after")" = "200" ] || fail "cleanup UNLOCK failed"

	printf '%s\n' "$wrong_output" >"$WORK_DIR/force-unlock-wrong-id.log"
	printf '%s\n' "$right_output" >"$WORK_DIR/force-unlock-correct-id.log"
)

pass "force-unlock behavior recorded"
