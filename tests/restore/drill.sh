#!/bin/sh
# SPDX-License-Identifier: MPL-2.0
#
# Restore drill for United's PocketBase data. It restores a backup artifact into
# a disposable data directory, creates a drill superuser and a harness group
# offline in that copy, starts united serve with the escrowed keys, runs the
# full Terraform harness against the restored instance in external mode, stops
# the server, and runs the full-history verifier. Every non-zero exit fails the
# drill.
#
# Prerequisites. Neither secret is stored inside a backup; both come from the
# operator's secret manager:
#
#   UNITED_MASTER_KEY      standard base64 of the escrowed 32-byte master key
#   UNITED_PB_ENCRYPTION   the escrowed 32-character PocketBase settings key
#
# Artifact modes:
#
#   builtin   DRILL_ARTIFACT_MODE=builtin
#             DRILL_ARTIFACT=/path/to/pb_backup.zip
#             PocketBase's own backup: one zip holding data.db, auxiliary.db,
#             and storage/. The zip is the pairing; there is nothing to match.
#
#   external  DRILL_ARTIFACT_MODE=external
#             DRILL_DATABASE_SNAPSHOT=/dir   (data.db, auxiliary.db)
#             DRILL_STORAGE_SNAPSHOT=/dir    (storage/)
#             Each snapshot must contain a pairing marker file named
#             DRILL_SNAPSHOT_ID with the same non-empty contents. If the
#             DRILL_SNAPSHOT_ID environment variable is exported, the marker
#             contents must equal it. The two snapshot directory timestamps
#             must be within DRILL_SNAPSHOT_TOLERANCE seconds (default 300).
#
# Optional:
#
#   DRILL_GROUP_ID, DRILL_USERNAME, DRILL_PASSWORD
#       When all three are set, the drill also reads one Terraform state
#       document from the restored server with Basic Auth. The name defaults
#       to DRILL_STATE_NAME (drill). The full Terraform harness remains the
#       release gate; this read only proves the restored server serves state.
#   DRILL_HARNESS_GROUP group created offline for the harness (default
#                       drill-harness; the artifact's own groups are untouched)
#   DRILL_HARNESS_WORK  harness work dir, relative to tests/ (default
#                       .work/restore-drill/harness-<mode>)
#   DRILL_SUPERUSER_EMAIL, DRILL_SUPERUSER_PASSWORD
#                       drill superuser for the lock-matrix expiry assertion
#                       (default a random local superuser)
#   TF                  Terraform client for the harness (default terraform;
#                       TF=tofu runs the OpenTofu path)
#   DRILL_PORT          first port to try (default 18091, 10 consecutive ports)
#   DRILL_WORK          work directory (default tests/.work/restore-drill)
#   DRILL_KEEP=1        keep the work directory after a successful run
#   BIN                 prebuilt united binary; by default the drill builds
#                       the current tree into the work directory
#
# Usage:
#
#   tests/restore/drill.sh --self-test
#   tests/restore/drill.sh
#
# --self-test needs no operator artifact: it boots a disposable server, seeds a
# group and one state document, stops it, builds both artifact modes, restores
# each into a fresh directory, and proves the pairing checks reject a marker
# mismatch and a timestamp divergence. It generates disposable keys when the
# escrowed ones are absent; a normal run always requires the escrowed keys.
#
# The drill needs terraform (or TF=tofu) and jq for the harness. The harness
# group and superuser live only in the disposable restored copy; the artifact is
# never modified.
#
# The output is plain and line-oriented. It never prints a key, a credential,
# state bytes, or a digest.

set -eu

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
REPO_ROOT=$(dirname "$(dirname "$SCRIPT_DIR")")
WORK=${DRILL_WORK:-"$REPO_ROOT/tests/.work/restore-drill"}
BIN=${BIN:-}
SELF_TEST=0
SERVER_PID=""
BASE_URL=""

say() { printf '%s\n' "$*"; }

fail() {
	printf 'FAIL: %s\n' "$*" >&2
	exit 1
}

usage() {
	awk 'NR > 2 && $0 == "set -eu" { exit } NR > 2 { sub(/^# ?/, ""); print }' "$0"
}

# mtime prints a file or directory modification time as epoch seconds. Prefer
# GNU stat; BSD stat uses -f. A GNU stat -c probe fails on BSD, and the reverse
# is not true (GNU stat -f prints the literal format), so probe GNU first.
mtime() {
	if stat -c %Y "$1" >/dev/null 2>&1; then
		stat -c %Y "$1"
	else
		stat -f %m "$1"
	fi
}

# random_hex prints 32 hex characters from the system random source.
random_hex() {
	if command -v openssl >/dev/null 2>&1; then
		openssl rand -hex 16
	else
		od -An -N16 -tx1 /dev/urandom | tr -d ' \n'
	fi
}

# stop_server stops the running serve process, waiting for a clean exit.
stop_server() {
	if [ -n "${SERVER_PID:-}" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
		kill "$SERVER_PID" 2>/dev/null || true

		n=0
		while kill -0 "$SERVER_PID" 2>/dev/null && [ "$n" -lt 15 ]; do
			sleep 1
			n=$((n + 1))
		done

		if kill -0 "$SERVER_PID" 2>/dev/null; then
			kill -9 "$SERVER_PID" 2>/dev/null || true
		fi

		wait "$SERVER_PID" 2>/dev/null || true
	fi

	SERVER_PID=""
	BASE_URL=""
}

# cleanup stops the server and keeps a failed run's work directory for
# diagnosis. The work directory lives under the git-ignored tests/.work/.
cleanup() {
	status=$?

	stop_server

	if [ "$status" -eq 0 ]; then
		if [ "${DRILL_KEEP:-0}" != "1" ]; then
			rm -rf "$WORK"
		fi
	else
		printf 'drill work directory kept for diagnosis: %s\n' "$WORK" >&2
	fi

	exit "$status"
}

trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# wait_health polls the health endpoint of the process in SERVER_PID.
wait_health() {
	url=$1
	n=0

	while [ "$n" -lt 30 ]; do
		if curl -fsS "$url/api/health" >/dev/null 2>&1; then
			return 0
		fi

		if ! kill -0 "$SERVER_PID" 2>/dev/null; then
			return 1
		fi

		sleep 1
		n=$((n + 1))
	done

	return 1
}

# start_server starts united serve on the first free port from DRILL_PORT and
# waits for health. It fails after ten consecutive ports.
start_server() {
	datadir=$1
	logfile=$2
	base=${DRILL_PORT:-18091}
	i=0

	while [ "$i" -lt 10 ]; do
		port=$((base + i))
		: >"$logfile"

		UNITED_DATA_DIR="$datadir" UNITED_LISTEN_ADDR="127.0.0.1:$port" \
			"$BIN" serve --http "127.0.0.1:$port" >>"$logfile" 2>&1 &
		SERVER_PID=$!

		if wait_health "http://127.0.0.1:$port"; then
			BASE_URL="http://127.0.0.1:$port"
			export BASE_URL
			return 0
		fi

		stop_server
		i=$((i + 1))
	done

	printf '\n--- %s (tail) ---\n' "$logfile" >&2
	tail -n 20 "$logfile" >&2 || true
	fail "could not start united serve on ports $base-$((base + 9))"
}

# check_builtin_artifact requires a PocketBase backup zip with the three parts
# the drill restores.
check_builtin_artifact() {
	archive=$1

	[ -f "$archive" ] || fail "built-in artifact not found: $archive"

	entries=$(unzip -Z1 "$archive") || fail "cannot list built-in artifact: $archive"

	for required in data.db auxiliary.db; do
		printf '%s\n' "$entries" | grep -qx "$required" ||
			fail "built-in artifact is missing $required"
	done

	printf '%s\n' "$entries" | grep -q '^storage/' ||
		fail "built-in artifact is missing storage/"
}

# pairing_check proves that two external snapshots are one point in time. It
# requires a DRILL_SNAPSHOT_ID marker in both snapshots and compares the
# snapshot timestamps against an explicit tolerance.
pairing_check() {
	db_snapshot=$1
	storage_snapshot=$2
	marker="DRILL_SNAPSHOT_ID"
	tolerance=${DRILL_SNAPSHOT_TOLERANCE:-300}

	if [ ! -f "$db_snapshot/$marker" ]; then
		printf 'pairing: the database snapshot has no %s marker\n' "$marker" >&2
		return 1
	fi

	if [ ! -f "$storage_snapshot/$marker" ]; then
		printf 'pairing: the file snapshot has no %s marker\n' "$marker" >&2
		return 1
	fi

	db_id=$(tr -d '[:space:]' <"$db_snapshot/$marker")
	storage_id=$(tr -d '[:space:]' <"$storage_snapshot/$marker")

	if [ -z "$db_id" ] || [ "$db_id" != "$storage_id" ]; then
		printf 'pairing: the database and file snapshot markers differ\n' >&2
		return 1
	fi

	if [ -n "${DRILL_SNAPSHOT_ID:-}" ] && [ "$DRILL_SNAPSHOT_ID" != "$db_id" ]; then
		printf 'pairing: the snapshot markers do not match DRILL_SNAPSHOT_ID\n' >&2
		return 1
	fi

	db_time=$(mtime "$db_snapshot")
	storage_time=$(mtime "$storage_snapshot")
	skew=$((db_time - storage_time))

	if [ "$skew" -lt 0 ]; then
		skew=$((-skew))
	fi

	if [ "$skew" -gt "$tolerance" ]; then
		printf 'pairing: the snapshot timestamps diverge by %ss, tolerance is %ss\n' \
			"$skew" "$tolerance" >&2
		return 1
	fi

	say "pairing check: pass (marker match, timestamp skew ${skew}s <= ${tolerance}s)"

	return 0
}

# run_verify runs the offline full-history verifier after the restored server
# stops, and fails on any non-zero exit. Only the summary lines are printed; the
# verifier never prints bytes, keys, or digests.
run_verify() {
	datadir=$1

	if ! output=$(UNITED_DATA_DIR="$datadir" "$BIN" verify --actor drill 2>&1); then
		printf '%s\n' "$output" >&2
		fail "united verify failed"
	fi

	printf '%s\n' "$output" | while IFS= read -r line; do
		if [ -n "$line" ]; then
			printf 'verify: %s\n' "$line"
		fi
	done

	return 0
}

# state_read optionally reads one Terraform state document from the restored
# server. It never prints the document.
state_read() {
	if [ -z "${DRILL_GROUP_ID:-}" ] || [ -z "${DRILL_USERNAME:-}" ] ||
		[ -z "${DRILL_PASSWORD:-}" ]; then
		return 0
	fi

	state_name=${DRILL_STATE_NAME:-drill}
	url="$BASE_URL/state/$DRILL_GROUP_ID/$state_name"

	code=$(curl -sS -o "$WORK/state-read.json" -w '%{http_code}' \
		-u "$DRILL_USERNAME:$DRILL_PASSWORD" "$url") ||
		fail "the restored server did not answer the state read"

	if [ "$code" != "200" ]; then
		fail "the restored server returned $code for the state read"
	fi

	if ! grep -q '"version"' "$WORK/state-read.json"; then
		fail "the restored state document has no version field"
	fi

	say "state read: ok (group $DRILL_GROUP_ID, state $state_name, http 200)"

	if [ "$SELF_TEST" -eq 1 ] && [ -f "$WORK/seed-state.json" ]; then
		cmp -s "$WORK/state-read.json" "$WORK/seed-state.json" ||
			fail "the restored state bytes do not match the seeded document"
		say "state compare: restored bytes match the seeded document"
	fi
}

# seed_restored creates a drill superuser and one harness group with its
# Terraform credential, offline, against the restored data directory. The
# restored copy is disposable, so the artifact's own groups and credentials are
# never used or changed.
seed_restored() {
	datadir=$1

	MATRIX_SUPERUSER_EMAIL=${DRILL_SUPERUSER_EMAIL:-drill-superuser@united.local}
	MATRIX_SUPERUSER_PASSWORD=${DRILL_SUPERUSER_PASSWORD:-$(random_hex)}
	export MATRIX_SUPERUSER_EMAIL MATRIX_SUPERUSER_PASSWORD

	if ! UNITED_DATA_DIR="$datadir" "$BIN" superuser upsert \
		"$MATRIX_SUPERUSER_EMAIL" "$MATRIX_SUPERUSER_PASSWORD" >/dev/null; then
		fail "could not create the drill superuser in the restored data directory"
	fi

	if ! seed_output=$(DEV=true UNITED_DATA_DIR="$datadir" "$BIN" dev-seed \
		--group "${DRILL_HARNESS_GROUP:-drill-harness}"); then
		fail "could not seed the harness group in the restored data directory"
	fi

	MATRIX_GROUP_ID=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_GROUP_ID=//p')
	TF_HTTP_USERNAME=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_USERNAME=//p')
	TF_HTTP_PASSWORD=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_PASSWORD=//p')

	[ -n "$MATRIX_GROUP_ID" ] || fail "dev-seed did not print a group id"
	[ -n "$TF_HTTP_USERNAME" ] || fail "dev-seed did not print a username"
	[ -n "$TF_HTTP_PASSWORD" ] || fail "dev-seed did not print a credential"

	export MATRIX_GROUP_ID TF_HTTP_USERNAME TF_HTTP_PASSWORD

	say "seed: created the drill superuser and harness group $MATRIX_GROUP_ID"
}

# run_harness runs the full Terraform harness against the restored server in
# external mode. The harness never starts, seeds, or stops a server itself.
run_harness() {
	mode=$1
	harness_work="${DRILL_HARNESS_WORK:-.work/restore-drill/harness-$mode}"

	say "harness: full Terraform harness against the restored instance"

	# Start from a clean work dir so a repeated drill cannot reuse a backend
	# configuration from another restored instance.
	rm -rf "$REPO_ROOT/$harness_work"

	if ! (
		cd "$REPO_ROOT"
		EXTERNAL=1 WORK="$harness_work" \
			make -C tests external
	); then
		fail "the Terraform harness failed against the restored instance"
	fi

	say "harness: pass"
}

# run_drill restores one artifact mode into a fresh data directory, seeds the
# harness group offline, runs the harness, and records the mode and result.
run_drill() {
	mode=$1
	source=$2
	storage=$3
	restored="$WORK/restore-$mode"

	rm -rf "$restored"
	mkdir -p "$restored"

	say "artifact mode: $mode"

	case "$mode" in
	builtin)
		check_builtin_artifact "$source"
		unzip -q "$source" -d "$restored"
		say "restore: extracted the built-in zip into a disposable data directory"
		say "pairing check: not required (one PocketBase backup)"
		;;
	external)
		pairing_check "$source" "$storage" ||
			fail "the database and file snapshots are not a matched pair"
		cp "$source/data.db" "$source/auxiliary.db" "$restored/"
		cp -R "$storage/storage" "$restored/storage"
		say "restore: copied the paired database and file snapshots"
		;;
	*)
		fail "unknown artifact mode: $mode"
		;;
	esac

	seed_restored "$restored"

	start_server "$restored" "$WORK/serve-$mode.log"
	say "listen: $BASE_URL"
	say "health: ok"

	state_read
	run_harness "$mode"

	stop_server

	# verify runs after the server stops so both processes never open the same
	# SQLite data directory at once.
	run_verify "$restored"

	say "result: pass ($mode)"
}

# build_binary uses BIN when the operator set it, otherwise it builds the
# current tree into the work directory so the drill always proves this revision.
build_binary() {
	if [ -n "$BIN" ]; then
		[ -x "$BIN" ] || fail "BIN is not executable: $BIN"

		return 0
	fi

	command -v go >/dev/null 2>&1 || fail "go is required to build the united binary"

	BIN="$WORK/united"

	(
		cd "$REPO_ROOT"
		go build -o "$BIN" ./cmd/united
	) || fail "could not build the united binary"
}

# self_test builds synthetic artifacts from a disposable seeded server and
# drills both modes, including the pairing rejections.
self_test() {
	command -v zip >/dev/null 2>&1 || fail "zip is required for --self-test"
	command -v unzip >/dev/null 2>&1 || fail "unzip is required for --self-test"
	command -v openssl >/dev/null 2>&1 || fail "openssl is required for --self-test"

	if [ -z "${UNITED_MASTER_KEY:-}" ] || [ -z "${UNITED_PB_ENCRYPTION:-}" ]; then
		UNITED_MASTER_KEY=$(openssl rand -base64 32)
		UNITED_PB_ENCRYPTION=$(openssl rand -hex 16)
		export UNITED_MASTER_KEY UNITED_PB_ENCRYPTION
		say "keys: generated disposable keys (self-test)"
	else
		say "keys: escrowed"
	fi

	seed_dir="$WORK/seed"
	mkdir -p "$seed_dir"

	say "self-test: seeding a disposable server"
	start_server "$seed_dir" "$WORK/seed.log"

	if ! seed_output=$(DEV=true UNITED_DATA_DIR="$seed_dir" "$BIN" dev-seed); then
		fail "dev-seed failed"
	fi

	DRILL_GROUP_ID=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_GROUP_ID=//p')
	DRILL_USERNAME=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_USERNAME=//p')
	DRILL_PASSWORD=$(printf '%s\n' "$seed_output" | sed -n 's/^UNITED_PASSWORD=//p')
	DRILL_STATE_NAME=drill
	export DRILL_GROUP_ID DRILL_USERNAME DRILL_PASSWORD DRILL_STATE_NAME

	[ -n "$DRILL_GROUP_ID" ] || fail "dev-seed did not print a group id"
	[ -n "$DRILL_USERNAME" ] || fail "dev-seed did not print a username"
	[ -n "$DRILL_PASSWORD" ] || fail "dev-seed did not print a credential"

	printf '{"version":4,"serial":1}' >"$WORK/seed-state.json"

	code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST \
		-u "$DRILL_USERNAME:$DRILL_PASSWORD" \
		-H 'Content-Type: application/json' \
		--data-binary "@$WORK/seed-state.json" \
		"$BASE_URL/state/$DRILL_GROUP_ID/drill") || fail "could not seed a state document"

	if [ "$code" != "200" ]; then
		fail "seeding a state document returned $code"
	fi

	stop_server

	say "self-test: building the built-in artifact"
	(
		cd "$seed_dir"
		zip -qr "$WORK/builtin.zip" data.db auxiliary.db storage
	) || fail "could not build the synthetic built-in artifact"

	say "self-test: building the external snapshots"
	db_snapshot="$WORK/external-db"
	storage_snapshot="$WORK/external-storage"
	rm -rf "$db_snapshot" "$storage_snapshot"
	mkdir -p "$db_snapshot" "$storage_snapshot"

	cp "$seed_dir/data.db" "$seed_dir/auxiliary.db" "$db_snapshot/"
	cp -R "$seed_dir/storage" "$storage_snapshot/storage"

	snapshot_id="drill-$(date +%s)"
	printf '%s\n' "$snapshot_id" >"$db_snapshot/DRILL_SNAPSHOT_ID"
	printf '%s\n' "$snapshot_id" >"$storage_snapshot/DRILL_SNAPSHOT_ID"
	touch "$db_snapshot" "$storage_snapshot"

	# Reject a marker mismatch without touching the real snapshots.
	neg_db="$WORK/neg-marker-db"
	neg_storage="$WORK/neg-marker-storage"
	rm -rf "$neg_db" "$neg_storage"
	mkdir -p "$neg_db" "$neg_storage/storage"
	printf 'snapshot-a\n' >"$neg_db/DRILL_SNAPSHOT_ID"
	printf 'snapshot-b\n' >"$neg_storage/DRILL_SNAPSHOT_ID"

	if (pairing_check "$neg_db" "$neg_storage" >/dev/null 2>&1); then
		fail "the pairing check accepted mismatched markers"
	fi

	say "pairing check: correctly refused mismatched markers"

	# Reject a marker value that does not match an explicit DRILL_SNAPSHOT_ID.
	DRILL_SNAPSHOT_ID="drill-does-not-match"
	export DRILL_SNAPSHOT_ID
	if (pairing_check "$db_snapshot" "$storage_snapshot" >/dev/null 2>&1); then
		fail "the pairing check accepted a DRILL_SNAPSHOT_ID that does not match the markers"
	fi
	unset DRILL_SNAPSHOT_ID
	say "pairing check: correctly refused a mismatched DRILL_SNAPSHOT_ID"

	# Reject snapshots whose timestamps diverge beyond the tolerance.
	timed_db="$WORK/neg-time-db"
	timed_storage="$WORK/neg-time-storage"
	rm -rf "$timed_db" "$timed_storage"
	mkdir -p "$timed_db" "$timed_storage/storage"
	printf 'snapshot-a\n' >"$timed_db/DRILL_SNAPSHOT_ID"
	printf 'snapshot-a\n' >"$timed_storage/DRILL_SNAPSHOT_ID"
	touch -t 202001010000 "$timed_db"
	touch -t 202101010000 "$timed_storage"

	if (pairing_check "$timed_db" "$timed_storage" >/dev/null 2>&1); then
		fail "the pairing check accepted diverging snapshots"
	fi

	say "pairing check: correctly refused diverging snapshot timestamps"

	run_drill builtin "$WORK/builtin.zip" ""
	run_drill external "$db_snapshot" "$storage_snapshot"

	say "self-test: pass"
}

# preflight checks the required tooling and escrowed keys.
preflight() {
	command -v curl >/dev/null 2>&1 || fail "curl is required"

	if [ "$SELF_TEST" -eq 0 ]; then
		[ -n "${UNITED_MASTER_KEY:-}" ] || fail "UNITED_MASTER_KEY is required"
		[ -n "${UNITED_PB_ENCRYPTION:-}" ] || fail "UNITED_PB_ENCRYPTION is required"
		[ "${#UNITED_PB_ENCRYPTION}" -eq 32 ] ||
			fail "UNITED_PB_ENCRYPTION must be exactly 32 characters"
	fi
}

main() {
	for arg in "$@"; do
		case "$arg" in
		--self-test)
			SELF_TEST=1
			;;
		-h | --help)
			usage
			exit 0
			;;
		*)
			fail "unknown argument: $arg (expected --self-test)"
			;;
		esac
	done

	mkdir -p "$WORK"
	preflight
	build_binary

	say "restore drill: start"
	say "work directory: $WORK"

	if [ "$SELF_TEST" -eq 1 ]; then
		self_test
		exit 0
	fi

	mode=${DRILL_ARTIFACT_MODE:-}

	case "$mode" in
	builtin)
		[ -n "${DRILL_ARTIFACT:-}" ] || fail "DRILL_ARTIFACT is required for builtin mode"
		say "keys: escrowed"
		run_drill builtin "$DRILL_ARTIFACT" ""
		;;
	external)
		[ -n "${DRILL_DATABASE_SNAPSHOT:-}" ] ||
			fail "DRILL_DATABASE_SNAPSHOT is required for external mode"
		[ -n "${DRILL_STORAGE_SNAPSHOT:-}" ] ||
			fail "DRILL_STORAGE_SNAPSHOT is required for external mode"
		say "keys: escrowed"
		run_drill external "$DRILL_DATABASE_SNAPSHOT" "$DRILL_STORAGE_SNAPSHOT"
		;;
	*)
		fail "DRILL_ARTIFACT_MODE must be builtin or external"
		;;
	esac

	say "restore drill: pass"
}

main "$@"
