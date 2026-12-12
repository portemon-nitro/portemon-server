#!/usr/bin/env bash
set -euo pipefail

# Behavior checks for the optional provider-neutral restic backup
# workflow, driven as a black box (run / maintain / status) against
# one local restic repository and a real server binary over a real
# SQLite database. No cloud account, network, or production host is
# required, and no provider credentials are fabricated: the
# repository is configured only through restic's native environment
# (RESTIC_REPOSITORY / RESTIC_PASSWORD_FILE), exactly as an operator
# would configure any local, SFTP, or S3-compatible repository.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
BACKUP="$ROOT/scripts/backup.sh"

[ -x "$BACKUP" ] || {
  printf 'error: backup workflow is missing or not executable: %s\n' "$BACKUP" >&2
  exit 1
}

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

command -v python3 >/dev/null 2>&1 || fail "python3 is required"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required"
command -v timeout >/dev/null 2>&1 || fail "timeout is required"

RESTIC_BIN="${RESTIC_BIN:-}"
if [ -z "$RESTIC_BIN" ]; then
  RESTIC_BIN="$(command -v restic || true)"
fi
[ -n "$RESTIC_BIN" ] && [ -x "$RESTIC_BIN" ] || fail "restic binary not found (set RESTIC_BIN or install the pinned restic)"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

mkdir -p "$TMP_DIR/bin" "$TMP_DIR/credentials" "$TMP_DIR/repos" "$TMP_DIR/data" "$TMP_DIR/state" "$TMP_DIR/staging"
chmod 0700 "$TMP_DIR/state" "$TMP_DIR/staging"

# --- server binary -------------------------------------------------
SERVER_BIN="${PORTEMON_SERVER_BIN:-}"
if [ -z "$SERVER_BIN" ] && [ -x "$ROOT/dist/portemon-server" ]; then
  SERVER_BIN="$ROOT/dist/portemon-server"
fi
if [ -z "$SERVER_BIN" ]; then
  command -v go >/dev/null 2>&1 || fail "go is required to build the server binary when dist/portemon-server is absent"
  SERVER_BIN="$TMP_DIR/bin/portemon-server"
  (cd "$ROOT" && CGO_ENABLED=0 go build -o "$SERVER_BIN" ./cmd/portemon-server) || fail "building the server binary failed"
fi
[ -x "$SERVER_BIN" ] || fail "server binary is not executable: $SERVER_BIN"
unset PORTEMON_SERVER_BIN

# --- fixtures ------------------------------------------------------
printf 'test-restic-repository-password\n' >"$TMP_DIR/credentials/restic-password"
chmod 0600 "$TMP_DIR/credentials/restic-password"

REPO="$TMP_DIR/repos/local"
REPO_ID=""
EXPECTED_REPO_ID=""
REPO_UNDER_TEST=""
STATUS_JSON="$TMP_DIR/state/status/restic.json"

# PORTEMON_BACKUP_* / PORTEMON_SERVER_BIN / RESTIC_* are passed only
# to backup.sh invocations: the server binary's strict env schema
# rejects unknown PORTEMON_* names, and backup.sh already strips
# the environment for its snapshot subprocess. EXPECTED_REPO_ID and
# REPO_UNDER_TEST override the happy-path repository identity/target
# for the refusal cases below.
run_backup() {
  env PORTEMON_MODE=development \
    PORTEMON_DATA_DIR="$TMP_DIR/data" \
    PORTEMON_BACKUP_REPOSITORY_ID="${EXPECTED_REPO_ID:-$REPO_ID}" \
    PORTEMON_SERVER_BIN="$SERVER_BIN" \
    PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" \
    PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" \
    PORTEMON_BACKUP_RESERVE_BYTES="${PORTEMON_BACKUP_RESERVE_BYTES:-268435456}" \
    RESTIC_BIN="$RESTIC_BIN" \
    RESTIC_REPOSITORY="${REPO_UNDER_TEST:-$REPO}" \
    RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
    "$BACKUP" "$@"
}

# Image-mode invocations (PORTEMON_IMAGE set) must fail closed on
# path validation before any container runtime is consulted; extra
# VAR=value arguments become env assignments (later assignments win).
run_backup_image_mode() {
  env PORTEMON_MODE=production \
    PORTEMON_DATA_DIR="$TMP_DIR/data" \
    PORTEMON_BACKUP_REPOSITORY_ID="$REPO_ID" \
    PORTEMON_IMAGE="fixture-image-unavailable" \
    PORTEMON_BACKUP_RESERVE_BYTES="268435456" \
    RESTIC_BIN="$RESTIC_BIN" \
    RESTIC_REPOSITORY="$REPO" \
    RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
    "$@" "$BACKUP" run
}

PORTEMON_MODE=development PORTEMON_DATA_DIR="$TMP_DIR/data" "$SERVER_BIN" init >/dev/null || fail "server init failed"

RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
  "$RESTIC_BIN" -r "$REPO" init >/dev/null 2>&1 || fail "restic init failed"
REPO_ID="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
  "$RESTIC_BIN" -r "$REPO" cat config 2>/dev/null)"
REPO_ID="$(printf '%s' "$REPO_ID" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
[ -n "$REPO_ID" ] || fail "could not read restic repository id"

# --- documented backup.env example exports to child processes ----
# A fresh shell sourcing the example (plainly, and via the
# documented `set -a` sequence) must hand RESTIC_REPOSITORY,
# RESTIC_PASSWORD_FILE and PORTEMON_BACKUP_REPOSITORY_ID to a
# child process; plain assignments would be invisible to the
# backup.sh child the operator then launches.
bash -c '. "$1"; [ -n "$(printenv RESTIC_REPOSITORY)" ] && [ -n "$(printenv RESTIC_PASSWORD_FILE)" ] && [ -n "$(printenv PORTEMON_BACKUP_REPOSITORY_ID)" ]' _ "$ROOT/deploy/backup.env.example" ||
  fail "sourcing deploy/backup.env.example does not export its settings to child processes"
bash -c 'set -a; . "$1"; set +a; [ -n "$(printenv RESTIC_REPOSITORY)" ] && [ -n "$(printenv RESTIC_PASSWORD_FILE)" ] && [ -n "$(printenv PORTEMON_BACKUP_REPOSITORY_ID)" ]' _ "$ROOT/deploy/backup.env.example" ||
  fail "documented set -a loading of deploy/backup.env.example does not reach child processes"
echo "ok: backup.env.example exports its settings to child processes when sourced"

status_field() {
  python3 -c '
import json, sys
obj = json.load(open(sys.argv[1]))
print(obj.get(sys.argv[2]) or "")
' "$STATUS_JSON" "$1"
}

expect_status() {
  local label="$1" field="$2" want="$3"
  local got
  got="$(status_field "$field")"
  [ "$got" = "$want" ] || fail "$label: status $field = $got, want $want"
}

repo_snapshot_count() {
  RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
    "$RESTIC_BIN" -r "$REPO" snapshots --json 2>/dev/null |
    python3 -c 'import json,sys; print(len(json.load(sys.stdin)))'
}

# --- run: success against a plain local repository -----------------
run_backup run >/dev/null 2>&1 || fail "backup run failed against a local restic repository configured only via native restic env"
expect_status "first run" outcome success
expect_status "first run" target restic
SNAP_ID="$(status_field restic_snapshot_id)"
[ -n "$SNAP_ID" ] || fail "status carries no restic snapshot id"
FIRST_SUCCESS="$(status_field last_success_at)"
echo "ok: provider-neutral backup run succeeds and records status"

# Split ownership layout: workflow state and snapshot runs live
# in the explicit scheduler dirs, never under the app data tree.
[ -f "$STATUS_JSON" ] || fail "status record not in scheduler state dir"
[ -f "$TMP_DIR/state/.backup-workflow.lock" ] || fail "workflow lock not in scheduler state dir"
ls "$TMP_DIR/staging/runs"/*/manifest.json >/dev/null 2>&1 || fail "snapshot runs not in staging dir"
[ ! -e "$TMP_DIR/data/backup-staging" ] || fail "backup workflow created state/staging under the app data tree"
echo "ok: state/status/lock and snapshot runs stay outside the data tree"

# --- independent restore drill --------------------------------------
RESTORE_DIR="$TMP_DIR/restored"
mkdir -p "$RESTORE_DIR"
RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
  "$RESTIC_BIN" -r "$REPO" restore "$SNAP_ID" --target "$RESTORE_DIR" >/dev/null 2>&1 ||
  fail "restic restore failed"
# The restored snapshot is an independent anchor: the real binary
# must db-check it as a data directory. Restic restores the
# backed-up absolute paths, so locate the snapshot directory.
RESTORED_RUN_DIR="$(find "$RESTORE_DIR" -name manifest.json -exec dirname {} \; | head -n 1)"
[ -n "$RESTORED_RUN_DIR" ] && [ -f "$RESTORED_RUN_DIR/portemon.db" ] || fail "restored snapshot layout unexpected"
PORTEMON_MODE=development PORTEMON_DATA_DIR="$RESTORED_RUN_DIR" "$SERVER_BIN" db-check >/dev/null || fail "restored snapshot failed db-check"
RESTORED_SERVICE_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["service_id"])' "$RESTORED_RUN_DIR/manifest.json")"
[ "$RESTORED_SERVICE_ID" = "$(status_field service_id)" ] || fail "restored manifest service_id mismatch"
echo "ok: independent restore passes db-check with matching service identity"

# --- native restic configuration is required -----------------------
# No repository identity, or no repository location at all, must
# refuse before any lock is taken or snapshot is attempted. There
# is no Portemon-owned backup config file to fall back to.
if env PORTEMON_MODE=development \
  PORTEMON_DATA_DIR="$TMP_DIR/data" \
  PORTEMON_SERVER_BIN="$SERVER_BIN" \
  PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" \
  PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" \
  PORTEMON_BACKUP_RESERVE_BYTES="268435456" \
  RESTIC_BIN="$RESTIC_BIN" \
  RESTIC_REPOSITORY="$REPO" \
  RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
  "$BACKUP" run >"$TMP_DIR/noid.out" 2>&1; then
  fail "backup run succeeded without PORTEMON_BACKUP_REPOSITORY_ID"
fi
grep -q "PORTEMON_BACKUP_REPOSITORY_ID is required" "$TMP_DIR/noid.out" || fail "missing-repository-id refusal did not name the problem: $(cat "$TMP_DIR/noid.out")"
if env PORTEMON_MODE=development \
  PORTEMON_DATA_DIR="$TMP_DIR/data" \
  PORTEMON_BACKUP_REPOSITORY_ID="$REPO_ID" \
  PORTEMON_SERVER_BIN="$SERVER_BIN" \
  PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" \
  PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" \
  PORTEMON_BACKUP_RESERVE_BYTES="268435456" \
  RESTIC_BIN="$RESTIC_BIN" \
  RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/restic-password" \
  "$BACKUP" run >"$TMP_DIR/norepo.out" 2>&1; then
  fail "backup run succeeded without RESTIC_REPOSITORY or RESTIC_REPOSITORY_FILE"
fi
grep -q "RESTIC_REPOSITORY" "$TMP_DIR/norepo.out" || fail "missing-repository refusal did not name the problem: $(cat "$TMP_DIR/norepo.out")"
echo "ok: missing expected repository id / repository location refuse before any work"

# --- repository identity mismatch refuses before upload ----------
EXPECTED_REPO_ID="0000000000000000000000000000000000000000000000000000000000000000"
if run_backup run >/dev/null 2>&1; then
  EXPECTED_REPO_ID=""
  fail "backup run succeeded against a mismatched repository id"
fi
EXPECTED_REPO_ID=""
expect_status "mismatch refusal" outcome error
expect_status "mismatch refusal" error_code repository_mismatch
[ "$(status_field last_success_at)" = "$FIRST_SUCCESS" ] || fail "failed run overwrote the last success timestamp"
echo "ok: repository mismatch is refused and prior success facts preserved"

# --- missing repository is never auto-initialized ------------------
MISSING_REPO="$TMP_DIR/repos/never-initialized"
REPO_UNDER_TEST="$MISSING_REPO"
if run_backup run >/dev/null 2>&1; then
  REPO_UNDER_TEST=""
  fail "backup run succeeded against a missing repository"
fi
REPO_UNDER_TEST=""
[ ! -e "$MISSING_REPO/config" ] || fail "backup workflow initialized a missing repository"
echo "ok: missing repository fails without auto-initialization"

# --- staging-space preflight refuses before snapshot/upload --
SNAPSHOTS_BEFORE="$(repo_snapshot_count)"
if PORTEMON_BACKUP_RESERVE_BYTES=2305843009213693951 run_backup run >"$TMP_DIR/space.out" 2>&1; then
  fail "backup run succeeded with an impossible staging reserve"
fi
grep -qi "insufficient free space" "$TMP_DIR/space.out" || fail "staging refusal did not explain itself: $(cat "$TMP_DIR/space.out")"
SNAPSHOTS_AFTER="$(repo_snapshot_count)"
[ "$SNAPSHOTS_BEFORE" = "$SNAPSHOTS_AFTER" ] || fail "staging-refused run uploaded a snapshot anyway"
# The failed preflight is a recorded attempt: status reports the
# failure immediately (prior success facts preserved) instead of
# reporting the previous success as healthy until it goes stale.
expect_status "staging refusal" outcome error
expect_status "staging refusal" error_code insufficient_space
[ "$(status_field last_success_at)" = "$FIRST_SUCCESS" ] || fail "staging refusal overwrote the last success timestamp"
[ -n "$(status_field restic_snapshot_id)" ] || fail "staging refusal dropped the last successful snapshot id"
if run_backup status >/dev/null 2>&1; then
  fail "status reported healthy immediately after a low-space failure"
fi
echo "ok: staging refusal records a failed attempt and status fails immediately"

# --- capacity probe failure refuses fail-closed -------------------
# A genuine probe failure (not merely a huge threshold): the
# database replaced by a symlink must refuse admission, record a
# failed attempt preserving the last success, and upload nothing.
# A malformed reserve likewise refuses as invalid_reserve.
SNAPSHOTS_BEFORE="$(repo_snapshot_count)"
mv "$TMP_DIR/data/portemon.db" "$TMP_DIR/data/portemon.db.real"
ln -s "$TMP_DIR/credentials/restic-password" "$TMP_DIR/data/portemon.db"
if run_backup run >"$TMP_DIR/probe.out" 2>&1; then
  rm -f "$TMP_DIR/data/portemon.db"
  mv "$TMP_DIR/data/portemon.db.real" "$TMP_DIR/data/portemon.db"
  fail "backup run succeeded when the capacity probe could not size a regular database"
fi
rm -f "$TMP_DIR/data/portemon.db"
mv "$TMP_DIR/data/portemon.db.real" "$TMP_DIR/data/portemon.db"
grep -qi "cannot determine live database/WAL size" "$TMP_DIR/probe.out" || fail "probe-failure refusal did not explain itself: $(cat "$TMP_DIR/probe.out")"
SNAPSHOTS_AFTER="$(repo_snapshot_count)"
[ "$SNAPSHOTS_BEFORE" = "$SNAPSHOTS_AFTER" ] || fail "probe-refused run uploaded a snapshot anyway"
expect_status "probe refusal" outcome error
expect_status "probe refusal" error_code insufficient_space
[ "$(status_field last_success_at)" = "$FIRST_SUCCESS" ] || fail "probe refusal overwrote the last success timestamp"
if PORTEMON_BACKUP_RESERVE_BYTES=not-a-number run_backup run >"$TMP_DIR/badreserve.out" 2>&1; then
  fail "backup run succeeded with a malformed staging reserve"
fi
grep -qi "invalid PORTEMON_BACKUP_RESERVE_BYTES" "$TMP_DIR/badreserve.out" || fail "malformed-reserve refusal did not explain itself: $(cat "$TMP_DIR/badreserve.out")"
expect_status "malformed reserve" error_code invalid_reserve
[ "$(status_field last_success_at)" = "$FIRST_SUCCESS" ] || fail "malformed-reserve refusal overwrote the last success timestamp"
if PORTEMON_BACKUP_RESERVE_BYTES=not-a-number run_backup maintain >"$TMP_DIR/badreserve-maintain.out" 2>&1; then
  fail "maintain succeeded with a malformed reserve"
fi
grep -qi "invalid PORTEMON_BACKUP_RESERVE_BYTES" "$TMP_DIR/badreserve-maintain.out" || fail "maintain malformed-reserve refusal did not explain itself: $(cat "$TMP_DIR/badreserve-maintain.out")"
echo "ok: capacity probe failure and malformed reserve refuse fail-closed, preserving last success"

# --- maintain applies the same capacity policy ---------------------
if PORTEMON_BACKUP_RESERVE_BYTES=2305843009213693951 run_backup maintain >"$TMP_DIR/maintain-space.out" 2>&1; then
  fail "maintain succeeded with an impossible staging reserve"
fi
grep -qi "insufficient free space" "$TMP_DIR/maintain-space.out" || fail "maintain refusal did not explain itself: $(cat "$TMP_DIR/maintain-space.out")"
echo "ok: maintain refuses below the configured safe threshold"

# --- concurrent workflow lock refuses before any work ------------
# With the workflow lock held, even a run that would fail the
# space preflight reports lock contention first: the preflight
# (and status recording) happen under the lock, never before it.
LOCK_FILE="$TMP_DIR/state/.backup-workflow.lock"
flock "$LOCK_FILE" -c 'sleep 5' &
LOCK_HOLDER=$!
# Poll until the holder actually owns the lock (a probe that
# cannot acquire it) instead of assuming a fixed sleep wins
# the race under load.
for _ in $(seq 1 50); do
  if ! flock -n "$LOCK_FILE" -c true 2>/dev/null; then
    break
  fi
  sleep 0.1
done
if PORTEMON_BACKUP_RESERVE_BYTES=2305843009213693951 run_backup run >"$TMP_DIR/lock.out" 2>&1; then
  kill "$LOCK_HOLDER" 2>/dev/null || true
  fail "backup run succeeded while the workflow lock was held"
fi
grep -q "another backup workflow run is in progress" "$TMP_DIR/lock.out" || fail "lock-held refusal did not name contention: $(cat "$TMP_DIR/lock.out")"
wait "$LOCK_HOLDER" 2>/dev/null || true
echo "ok: workflow lock contention refuses before the space preflight"

# --- maintain: retention and repository check ----------------------
PORTEMON_BACKUP_READ_DATA=1 run_backup maintain >/dev/null 2>&1 || fail "backup maintain failed"
echo "ok: maintain (forget + check --read-data) passes"

# --- status staleness ----------------------------------------------
# The mismatch/missing runs above recorded outcome=error, so
# status correctly fails until a success lands again.
run_backup run >/dev/null 2>&1 || fail "recovery backup run failed"
STATUS_OUT="$(run_backup status)"
printf '%s' "$STATUS_OUT" | python3 -c 'import json,sys; record=json.load(sys.stdin)["restic"]; assert record["target"] == "restic" and record["outcome"] == "success", record' ||
  fail "status does not print the provider-neutral restic record: $STATUS_OUT"
python3 - "$STATUS_JSON" <<'PY'
import json, sys
path = sys.argv[1]
record = json.load(open(path))
record["last_success_at"] = "2000-01-01T00:00:00Z"
with open(path, "w") as handle:
    json.dump(record, handle)
PY
if run_backup status >/dev/null 2>&1; then
  fail "stale status reported healthy"
fi
echo "ok: status detects stale success records"

# --- image mode fails closed without independent trusted paths ---
if run_backup_image_mode >"$TMP_DIR/img-nostate.out" 2>&1; then
  fail "image-mode run succeeded without PORTEMON_BACKUP_STATE_DIR"
fi
grep -q "PORTEMON_BACKUP_STATE_DIR is required in image mode" "$TMP_DIR/img-nostate.out" || fail "missing-state refusal did not name the problem: $(cat "$TMP_DIR/img-nostate.out")"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" >"$TMP_DIR/img-nostaging.out" 2>&1; then
  fail "image-mode run succeeded without PORTEMON_BACKUP_STAGING_DIR"
fi
grep -q "PORTEMON_BACKUP_STAGING_DIR is required in image mode" "$TMP_DIR/img-nostaging.out" || fail "missing-staging refusal did not name the problem: $(cat "$TMP_DIR/img-nostaging.out")"
mkdir -p "$TMP_DIR/data/state"
chmod 0700 "$TMP_DIR/data/state"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/data/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" >"$TMP_DIR/img-statedata.out" 2>&1; then
  fail "image-mode run succeeded with state inside the data tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-statedata.out" || fail "overlapping-state refusal did not name the problem: $(cat "$TMP_DIR/img-statedata.out")"
mkdir -p "$TMP_DIR/data/staging"
chmod 0700 "$TMP_DIR/data/staging"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/data/staging" >"$TMP_DIR/img-stagingdata.out" 2>&1; then
  fail "image-mode run succeeded with staging inside the data tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-stagingdata.out" || fail "overlapping-staging refusal did not name the problem: $(cat "$TMP_DIR/img-stagingdata.out")"
mkdir -p "$TMP_DIR/both"
chmod 0700 "$TMP_DIR/both"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/both" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/both" >"$TMP_DIR/img-both.out" 2>&1; then
  fail "image-mode run succeeded with state == staging"
fi
grep -q "separate from each other" "$TMP_DIR/img-both.out" || fail "shared-dir refusal did not name the problem: $(cat "$TMP_DIR/img-both.out")"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/no-such-staging" >"$TMP_DIR/img-nodir.out" 2>&1; then
  fail "image-mode run succeeded with a missing staging directory"
fi
grep -q "PORTEMON_BACKUP_STAGING_DIR must be an existing real directory" "$TMP_DIR/img-nodir.out" || fail "missing-staging-dir refusal did not name the problem: $(cat "$TMP_DIR/img-nodir.out")"
printf 'staging-file\n' >"$TMP_DIR/staging-file"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging-file" >"$TMP_DIR/img-file.out" 2>&1; then
  fail "image-mode run succeeded with a regular file as staging"
fi
grep -q "PORTEMON_BACKUP_STAGING_DIR must be an existing real directory" "$TMP_DIR/img-file.out" || fail "file-staging refusal did not name the problem: $(cat "$TMP_DIR/img-file.out")"
mkdir -p "$TMP_DIR/victim"
printf 'victim\n' >"$TMP_DIR/victim/keep.txt"
ln -s "$TMP_DIR/victim" "$TMP_DIR/staging-link"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging-link" >"$TMP_DIR/img-link.out" 2>&1; then
  fail "image-mode run succeeded with a symlinked staging path"
fi
grep -q "PORTEMON_BACKUP_STAGING_DIR must be an existing real directory" "$TMP_DIR/img-link.out" || fail "symlink-staging refusal did not name the problem: $(cat "$TMP_DIR/img-link.out")"
[ ! -e "$TMP_DIR/victim/runs" ] || fail "symlinked staging refusal still created runs inside the victim directory"
grep -qx victim "$TMP_DIR/victim/keep.txt" || fail "victim file modified through symlinked staging"
echo "ok: image mode refuses missing, overlapping, non-directory, and symlinked trusted paths"

# --- resolved roots: a data alias must not hide overlap ------------
# The data directory reached through a symlink that resolves onto
# the staging tree is the same directory: disjointness is judged
# on resolved roots, not on the configured spellings.
ln -s "$TMP_DIR/staging" "$TMP_DIR/data-alias"
if run_backup_image_mode PORTEMON_DATA_DIR="$TMP_DIR/data-alias" PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" >"$TMP_DIR/img-alias.out" 2>&1; then
  fail "image-mode run succeeded with the data directory aliased onto the staging tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-alias.out" || fail "aliased-overlap refusal did not name the problem: $(cat "$TMP_DIR/img-alias.out")"
ln -s "$TMP_DIR/data" "$TMP_DIR/data-link"
if run_backup_image_mode PORTEMON_DATA_DIR="$TMP_DIR/data-link" PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/data/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" >"$TMP_DIR/img-alias2.out" 2>&1; then
  fail "image-mode run succeeded with state inside the aliased data tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-alias2.out" || fail "aliased-state-overlap refusal did not name the problem: $(cat "$TMP_DIR/img-alias2.out")"
echo "ok: overlapping resolved roots are refused even through a data symlink alias"

# --- scheduler roots must be scheduler-owned and private -----------
# A group/world-accessible state directory is misprovisioned: the
# workflow refuses before creating its lock file there. (Under a
# root scheduler the same check requires root ownership; here the
# test user is the scheduler, so its own 0700 directories pass and
# a 0755 directory fails.)
mkdir -p "$TMP_DIR/badmode-state"
chmod 0755 "$TMP_DIR/badmode-state"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/badmode-state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" >"$TMP_DIR/img-badmode.out" 2>&1; then
  fail "image-mode run succeeded with a group/world-accessible scheduler state directory"
fi
grep -q "owned by the backup scheduler" "$TMP_DIR/img-badmode.out" || fail "misprovisioned-state refusal did not name the problem: $(cat "$TMP_DIR/img-badmode.out")"
[ ! -e "$TMP_DIR/badmode-state/.backup-workflow.lock" ] || fail "misprovisioned-state refusal still created the workflow lock"
chmod 0700 "$TMP_DIR/badmode-state"
echo "ok: misprovisioned scheduler roots are refused before touching them"

# --- correctly provisioned roots pass validation -------------------
# With scheduler-owned private roots and a disjoint existing data
# directory, validation passes and the run proceeds as far as the
# container runtime — here a deliberately missing one, so the
# refusal must name the runtime, never a trusted path.
mkdir -p "$TMP_DIR/good-state" "$TMP_DIR/good-staging"
chmod 0700 "$TMP_DIR/good-state" "$TMP_DIR/good-staging"
if run_backup_image_mode PORTEMON_CONTAINER_RUNTIME="portemon-test-no-such-runtime" PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/good-state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/good-staging" >"$TMP_DIR/img-good.out" 2>&1; then
  fail "image-mode run succeeded with a missing container runtime"
fi
grep -q "container runtime not found" "$TMP_DIR/img-good.out" || fail "valid-paths run did not reach the container runtime check: $(cat "$TMP_DIR/img-good.out")"
if grep -q "separate from each other\|separate from the data directory\|owned by the backup scheduler\|existing real directory" "$TMP_DIR/img-good.out"; then
  fail "valid-paths run was refused by trusted-path validation: $(cat "$TMP_DIR/img-good.out")"
fi
echo "ok: correctly provisioned scheduler roots pass trusted-path validation"

# --- substituted snapshot files are never uploaded -----------------
# A snapshot producer that plants a symlink where the database
# belongs must be rejected by host-side validation before any
# manifest read or restic upload traverses it.
printf 'victim-db\n' >"$TMP_DIR/victim-db.txt"
cat >"$TMP_DIR/bin/fake-snapshot" <<EOF
#!/usr/bin/env bash
set -eu
out=""
while [ "\$#" -gt 0 ]; do
  case "\$1" in
  --output) out="\$2"; shift 2 ;;
  *) shift ;;
  esac
done
mkdir -p "\$out"
ln -s "$TMP_DIR/victim-db.txt" "\$out/portemon.db"
printf '{}\n' >"\$out/manifest.json"
EOF
chmod +x "$TMP_DIR/bin/fake-snapshot"
SNAPSHOTS_BEFORE="$(repo_snapshot_count)"
REAL_SERVER_BIN="$SERVER_BIN"
SERVER_BIN="$TMP_DIR/bin/fake-snapshot"
if run_backup run >"$TMP_DIR/fake-snap.out" 2>&1; then
  SERVER_BIN="$REAL_SERVER_BIN"
  fail "backup run accepted a symlinked snapshot database"
fi
SERVER_BIN="$REAL_SERVER_BIN"
grep -q "failed validation" "$TMP_DIR/fake-snap.out" || fail "symlinked snapshot refusal did not name validation: $(cat "$TMP_DIR/fake-snap.out")"
SNAPSHOTS_AFTER="$(repo_snapshot_count)"
[ "$SNAPSHOTS_BEFORE" = "$SNAPSHOTS_AFTER" ] || fail "symlinked snapshot was uploaded anyway"
grep -qx victim-db "$TMP_DIR/victim-db.txt" || fail "victim file modified through symlinked snapshot"
expect_status "symlink snapshot refusal" outcome error
expect_status "symlink snapshot refusal" error_code snapshot_failed
echo "ok: symlinked snapshot files are rejected before upload and record a failed run"

printf '\nall backup checks passed\n'
