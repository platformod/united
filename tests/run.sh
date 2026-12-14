#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
#
# End-to-end Terraform harness for United's HTTP state backend. It builds
# nothing itself. Every generated artifact (backend config, state archives,
# logs, .terraform) lives under WORK, which is git-ignored.
#
# Two modes:
#
#   Default: creates fresh secrets and a disposable data directory, starts
#   united serve, seeds a group, runs the full harness, and stops the server.
#
#   EXTERNAL=1: runs the same harness against an already-running server. The
#   caller must supply BASE_URL, MATRIX_GROUP_ID, TF_HTTP_USERNAME, and
#   TF_HTTP_PASSWORD. MATRIX_SUPERUSER_EMAIL and MATRIX_SUPERUSER_PASSWORD keep
#   the same-ID replay expiry assertion; without them, only that assertion is
#   skipped with a log line. External mode generates no secrets, creates no data
#   directory, seeds nothing, and never starts or kills a server.

set -euo pipefail

cd "$(dirname "$0")"

TF="${TF:-terraform}"
PORT="${PORT:-18090}"
WORK="${WORK:-.work}"
BIN="${BIN:-../dist/united}"
EXTERNAL="${EXTERNAL:-0}"
WORK_DIR="$PWD/$WORK"

export TF_IN_AUTOMATION=1
export CHECKPOINT_DISABLE=1

say() { printf '\n== %s ==\n' "$*"; }
fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

sha256_file() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	else
		shasum -a 256 "$1" | awk '{print $1}'
	fi
}

# plan_no_changes runs a detailed-exitcode plan and requires "no changes".
plan_no_changes() {
	local code
	set +e
	"$TF" plan -input=false -no-color -detailed-exitcode "$@" >"$WORK_DIR/plan.log" 2>&1
	code=$?
	set -e

	if [ "$code" -ne 0 ]; then
		cat "$WORK_DIR/plan.log" >&2
		fail "plan exit code = $code, want 0 (no changes)"
	fi
}

# plan_has_changes requires a detailed-exitcode plan that proposes changes.
plan_has_changes() {
	local code
	set +e
	"$TF" plan -input=false -no-color -detailed-exitcode "$@" >"$WORK_DIR/plan.log" 2>&1
	code=$?
	set -e

	if [ "$code" -ne 2 ]; then
		cat "$WORK_DIR/plan.log" >&2
		fail "plan exit code = $code, want 2 (changes)"
	fi
}

server_pid=""

# cleanup stops the harness-owned server, if any. External mode never starts
# one, so cleanup is a no-op there.
cleanup() {
	local status=$?

	if [ -n "$server_pid" ] && kill -0 "$server_pid" 2>/dev/null; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
	fi

	if [ "$status" -ne 0 ] && [ -n "$server_pid" ] && [ -f "$WORK_DIR/united.log" ]; then
		printf '\n--- united.log (tail) ---\n' >&2
		tail -n 40 "$WORK_DIR/united.log" >&2 || true
	fi

	exit "$status"
}
trap cleanup EXIT

if [ "$EXTERNAL" = "1" ]; then
	# Explicit checks keep the exit status: a ${var:?} expansion error runs the
	# EXIT trap with status 0 under bash.
	[ -n "${BASE_URL:-}" ] || fail "BASE_URL is required when EXTERNAL=1"
	[ -n "${MATRIX_GROUP_ID:-}" ] || fail "MATRIX_GROUP_ID is required when EXTERNAL=1"
	[ -n "${TF_HTTP_USERNAME:-}" ] || fail "TF_HTTP_USERNAME is required when EXTERNAL=1"
	[ -n "${TF_HTTP_PASSWORD:-}" ] || fail "TF_HTTP_PASSWORD is required when EXTERNAL=1"
	export BASE_URL WORK_DIR MATRIX_GROUP_ID TF_HTTP_USERNAME TF_HTTP_PASSWORD

	# Start from a clean work dir so a previous run against another server or
	# group cannot leave a stale backend configuration behind.
	rm -rf "$WORK_DIR"
	mkdir -p "$WORK_DIR"
	say "external mode: $BASE_URL (group $MATRIX_GROUP_ID)"
else
	BASE_URL="http://127.0.0.1:${PORT}"
	export BASE_URL WORK_DIR

	# Fresh independent secrets and a disposable data directory on every run.
	export UNITED_MASTER_KEY="$(openssl rand -base64 32)"
	export UNITED_PB_ENCRYPTION="$(openssl rand -hex 16)"
	export UNITED_DATA_DIR="$WORK_DIR/pb_data"
	export UNITED_LISTEN_ADDR="127.0.0.1:${PORT}"

	rm -rf "$WORK_DIR"
	mkdir -p "$WORK_DIR"

	# The lock matrix reads lock_expires_at through the superuser API to prove a
	# same-ID replay does not extend the lease.
	export MATRIX_SUPERUSER_EMAIL="matrix@united.local"
	export MATRIX_SUPERUSER_PASSWORD="$(openssl rand -hex 16)"

	say "build check"
	[ -x "$BIN" ] || fail "$BIN is missing; run make -C tests test (it builds first)"

	say "create the matrix superuser"
	"$BIN" superuser upsert "$MATRIX_SUPERUSER_EMAIL" "$MATRIX_SUPERUSER_PASSWORD" >/dev/null

	say "start united serve"
	"$BIN" serve >"$WORK_DIR/united.log" 2>&1 &
	server_pid=$!
fi

for _ in $(seq 1 60); do
	if curl -fsS "$BASE_URL/api/health" >/dev/null 2>&1; then
		break
	fi
	sleep 0.5
done
curl -fsS "$BASE_URL/api/health" >/dev/null || fail "server did not become healthy"

if [ "$EXTERNAL" != "1" ]; then
	say "seed the group ($TF)"
	seed_output="$(DEV=true "$BIN" dev-seed)"

	MATRIX_GROUP_ID="$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_GROUP_ID=//p')"
	TF_HTTP_USERNAME="$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_USERNAME=//p')"
	TF_HTTP_PASSWORD="$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_PASSWORD=//p')"

	[ -n "$MATRIX_GROUP_ID" ] || fail "dev-seed did not print UNITED_GROUP_ID"
	[ -n "$TF_HTTP_USERNAME" ] || fail "dev-seed did not print UNITED_USERNAME"
	[ -n "$TF_HTTP_PASSWORD" ] || fail "dev-seed did not print UNITED_PASSWORD"

	# Never echo the one-time credential into logs or CI output.
	printf 'seeded group %s\n' "$MATRIX_GROUP_ID"

	export MATRIX_GROUP_ID TF_HTTP_USERNAME TF_HTTP_PASSWORD
fi

TF_DIR="$WORK_DIR/tf"
mkdir -p "$TF_DIR"
cp main.tf "$TF_DIR/main.tf"

cat >"$WORK_DIR/backend.hcl" <<EOF
address        = "${BASE_URL}/state/${MATRIX_GROUP_ID}/me"
lock_address   = "${BASE_URL}/state/${MATRIX_GROUP_ID}/me"
unlock_address = "${BASE_URL}/state/${MATRIX_GROUP_ID}/me"
EOF

say "terraform harness: init, plan, apply, refresh, update, destroy"
(
	cd "$TF_DIR"
	"$TF" version
	"$TF" init -input=false -no-color -backend-config="$WORK_DIR/backend.hcl"
	"$TF" plan -input=false -no-color
	"$TF" apply -auto-approve -input=false -no-color
	"$TF" refresh -no-color
	"$TF" state pull >"$WORK_DIR/state-after-apply.tfstate"

	jq -e '.resources | length == 1' "$WORK_DIR/state-after-apply.tfstate" >/dev/null ||
		fail "state pull after apply does not contain exactly one resource"

	"$TF" state pull | jq -e '.resources[0].instances[0].attributes.keepers.changer == "foo"' >/dev/null ||
		fail "state pull after apply has the wrong changer keeper"

	plan_has_changes -var changer=changed
	"$TF" apply -auto-approve -input=false -no-color -var changer=changed

	"$TF" state pull | jq -e '.resources[0].instances[0].attributes.keepers.changer == "changed"' >/dev/null ||
		fail "state pull after the update has the old changer keeper"

	"$TF" state pull >"$WORK_DIR/state-after-update.tfstate"
	plan_no_changes -var changer=changed

	"$TF" destroy -auto-approve -input=false -no-color -var changer=changed
	"$TF" state pull >"$WORK_DIR/state-after-destroy.tfstate"

	jq -e '.resources | length == 0' "$WORK_DIR/state-after-destroy.tfstate" >/dev/null ||
		fail "final state pull does not have an empty resource list"
)

say "migration test: local state to the HTTP backend"
MIG_DIR="$WORK_DIR/migration"
mkdir -p "$MIG_DIR"
cp backends/main.tf "$MIG_DIR/main.tf"
printf 'terraform {\n  backend "local" {}\n}\n' >"$MIG_DIR/backend.tf"

cat >"$WORK_DIR/migration-backend.hcl" <<EOF
address        = "${BASE_URL}/state/${MATRIX_GROUP_ID}/migrate"
lock_address   = "${BASE_URL}/state/${MATRIX_GROUP_ID}/migrate"
unlock_address = "${BASE_URL}/state/${MATRIX_GROUP_ID}/migrate"
EOF

# The failed-destination case points the state address at a tombstoned state:
# GET is a 404 (treated as empty) and POST is a 409, while lock_address and
# unlock_address point at a healthy state so the failure happens on the push
# rather than on the lock.
REJECTED_STATE="migrate-rejected"
REJECTED_URL="$BASE_URL/state/${MATRIX_GROUP_ID}/${REJECTED_STATE}"
REJECTED_LOCK_URL="$BASE_URL/state/${MATRIX_GROUP_ID}/migrate-lock"
cat >"$WORK_DIR/migration-rejected-backend.hcl" <<EOF
address        = "${REJECTED_URL}"
lock_address   = "${REJECTED_LOCK_URL}"
unlock_address = "${REJECTED_LOCK_URL}"
EOF

printf '{"version":4,"serial":1}' >"$WORK_DIR/rejected-seed.json"
curl -sS -f -o /dev/null -X POST -u "$TF_HTTP_USERNAME:$TF_HTTP_PASSWORD" \
	-H 'Content-Type: application/json' \
	--data-binary "@$WORK_DIR/rejected-seed.json" "$REJECTED_URL" ||
	fail "could not seed the rejected destination"
curl -sS -f -o /dev/null -X DELETE -u "$TF_HTTP_USERNAME:$TF_HTTP_PASSWORD" "$REJECTED_URL" ||
	fail "could not tombstone the rejected destination"

(
	cd "$MIG_DIR"
	"$TF" init -input=false -no-color
	"$TF" apply -auto-approve -input=false -no-color
	"$TF" state pull >"$WORK_DIR/migration-before.tfstate"
	"$TF" state list >"$WORK_DIR/migration-before.list"

	local_state_sha="$(sha256_file terraform.tfstate)"
	local_backend_sha="$(sha256_file .terraform/terraform.tfstate)"

	printf 'terraform {\n  backend "http" {}\n}\n' >backend.tf

	# A destination that rejects the state POST must fail without touching the
	# source state or the recorded backend configuration.
	set +e
	"$TF" init -input=false -no-color -migrate-state -force-copy \
		-backend-config="$WORK_DIR/migration-rejected-backend.hcl" \
		>"$WORK_DIR/migration-failed.log" 2>&1
	failed_code=$?
	set -e

	[ "$failed_code" -ne 0 ] || fail "migration with a failing destination POST succeeded"
	grep -q '409' "$WORK_DIR/migration-failed.log" ||
		fail "the failed migration did not fail on the destination POST (expected 409)"

	[ "$(sha256_file terraform.tfstate)" = "$local_state_sha" ] ||
		fail "failed migration changed the local state file"
	[ "$(sha256_file .terraform/terraform.tfstate)" = "$local_backend_sha" ] ||
		fail "failed migration changed .terraform/terraform.tfstate"

	# Retry against an untouched destination.
	"$TF" init -input=false -no-color -migrate-state -force-copy \
		-backend-config="$WORK_DIR/migration-backend.hcl"

	"$TF" state list >"$WORK_DIR/migration-after.list"
	cmp "$WORK_DIR/migration-before.list" "$WORK_DIR/migration-after.list" ||
		fail "state list changed across the backend migration"

	# Terraform assigns the destination a fresh lineage during migration, so
	# compare the serial and every resource, not the raw file bytes.
	"$TF" state pull >"$WORK_DIR/migration-after.tfstate"
	jq -S '{serial, resources}' "$WORK_DIR/migration-before.tfstate" >"$WORK_DIR/migration-before.normalized"
	jq -S '{serial, resources}' "$WORK_DIR/migration-after.tfstate" >"$WORK_DIR/migration-after.normalized"
	cmp "$WORK_DIR/migration-before.normalized" "$WORK_DIR/migration-after.normalized" ||
		fail "serial or resources changed across the backend migration"

	plan_no_changes
)

say "lock matrix"
bash ./lock-matrix.sh

say "force-unlock behavior ($TF)"
bash ./force-unlock.sh

say "harness passed with $("$TF" version | head -n 1)"
