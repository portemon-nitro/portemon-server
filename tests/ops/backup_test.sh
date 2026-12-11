#!/usr/bin/env bash
set -euo pipefail

# Behavior checks for the B2-only backup workflow, driven as a
# black box (run / maintain / status) against one local restic
# repository and a real server binary over a real SQLite database.
# No cloud account, network, or production host is required. The
# fixture configures only the B2 destination: there are no OCI
# credentials, endpoints, or config keys anywhere in the run.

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
printf 'test-b2-key-id-value\n' >"$TMP_DIR/credentials/b2-key-id"
printf 'test-b2-secret-key-value\n' >"$TMP_DIR/credentials/b2-secret-key"
printf 'test-b2-repository-password\n' >"$TMP_DIR/credentials/b2-password"
chmod 0600 "$TMP_DIR/credentials/"*

# PORTEMON_BACKUP_* / PORTEMON_SERVER_BIN are passed only to
# backup.sh invocations: the server binary's strict env schema
# rejects unknown PORTEMON_* names, and backup.sh already strips
# the environment for its snapshot subprocess.
run_backup() {
  env PORTEMON_MODE=development \
    PORTEMON_DATA_DIR="$TMP_DIR/data" \
    PORTEMON_BACKUP_CONFIG="$TMP_DIR/backup-config" \
    PORTEMON_SERVER_BIN="$SERVER_BIN" \
    PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" \
    PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" \
    PORTEMON_BACKUP_RESERVE_BYTES="${PORTEMON_BACKUP_RESERVE_BYTES:-268435456}" \
    RESTIC_BIN="$RESTIC_BIN" \
    "$BACKUP" "$@"
}

# Image-mode invocations (PORTEMON_IMAGE set) must fail closed
# on path validation before any container runtime is consulted;
# extra VAR=value arguments become env assignments.
run_backup_image_mode() {
  env PORTEMON_MODE=production \
    PORTEMON_DATA_DIR="$TMP_DIR/data" \
    PORTEMON_BACKUP_CONFIG="$TMP_DIR/backup-config" \
    PORTEMON_IMAGE="fixture-image-unavailable" \
    PORTEMON_BACKUP_RESERVE_BYTES="268435456" \
    RESTIC_BIN="$RESTIC_BIN" \
    "$@" "$BACKUP" run
}

PORTEMON_MODE=development PORTEMON_DATA_DIR="$TMP_DIR/data" "$SERVER_BIN" init >/dev/null || fail "server init failed"

REPO_B2="$TMP_DIR/repos/b2"
RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" \
  AWS_ACCESS_KEY_ID=test-b2-key-id AWS_SECRET_ACCESS_KEY=test-b2-secret-key \
  "$RESTIC_BIN" -r "$REPO_B2" init >/dev/null 2>&1 || fail "restic init failed"
REPO_ID="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" \
  AWS_ACCESS_KEY_ID=test-b2-key-id AWS_SECRET_ACCESS_KEY=test-b2-secret-key \
  "$RESTIC_BIN" -r "$REPO_B2" cat config 2>/dev/null)"
REPO_ID="$(printf '%s' "$REPO_ID" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
[ -n "$REPO_ID" ] || fail "could not read restic repository id"

write_config() {
  local repo="$1" repo_id="$2"
  cat >"$TMP_DIR/backup-config" <<EOF
b2_repository=$repo
b2_repository_id=$repo_id
b2_region=test-region-b2
b2_key_id_file=$TMP_DIR/credentials/b2-key-id
b2_secret_key_file=$TMP_DIR/credentials/b2-secret-key
b2_password_file=$TMP_DIR/credentials/b2-password
EOF
}
write_config "$REPO_B2" "$REPO_ID"

status_field() {
  python3 -c '
import json, sys
obj = json.load(open(sys.argv[1]))
print(obj.get(sys.argv[2]) or "")
' "$TMP_DIR/state/status/b2.json" "$1"
}

expect_status() {
  local label="$1" field="$2" want="$3"
  local got
  got="$(status_field "$field")"
  [ "$got" = "$want" ] || fail "$label: status $field = $got, want $want"
}

# --- run: success against B2 only ----------------------------------
run_backup run >/dev/null 2>&1 || fail "backup run failed with B2-only config"
expect_status "first run" outcome success
expect_status "first run" target b2
SNAP_ID="$(status_field restic_snapshot_id)"
[ -n "$SNAP_ID" ] || fail "status carries no restic snapshot id"
FIRST_SUCCESS="$(status_field last_success_at)"
echo "ok: B2-only backup run succeeds and records status"

# Split ownership layout: workflow state and snapshot runs live
# in the explicit scheduler dirs, never under the app data tree.
[ -f "$TMP_DIR/state/status/b2.json" ] || fail "status record not in scheduler state dir"
[ -f "$TMP_DIR/state/.backup-workflow.lock" ] || fail "workflow lock not in scheduler state dir"
ls "$TMP_DIR/staging/runs"/*/manifest.json >/dev/null 2>&1 || fail "snapshot runs not in staging dir"
[ ! -e "$TMP_DIR/data/backup-staging" ] || fail "backup workflow created state/staging under the app data tree"
echo "ok: state/status/lock and snapshot runs stay outside the data tree"

# --- independent restore drill --------------------------------------
RESTORE_DIR="$TMP_DIR/restored"
mkdir -p "$RESTORE_DIR"
RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" \
  AWS_ACCESS_KEY_ID=test-b2-key-id AWS_SECRET_ACCESS_KEY=test-b2-secret-key \
  "$RESTIC_BIN" -r "$REPO_B2" restore "$SNAP_ID" --target "$RESTORE_DIR" >/dev/null 2>&1 ||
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

# --- repository identity mismatch refuses before upload ----------
write_config "$REPO_B2" "0000000000000000000000000000000000000000000000000000000000000000"
if run_backup run >/dev/null 2>&1; then
  fail "backup run succeeded against a mismatched repository id"
fi
expect_status "mismatch refusal" outcome error
expect_status "mismatch refusal" error_code repository_mismatch
[ "$(status_field last_success_at)" = "$FIRST_SUCCESS" ] || fail "failed run overwrote the last success timestamp"
echo "ok: repository mismatch is refused and prior success facts preserved"

# --- missing repository is never auto-initialized ------------------
MISSING_REPO="$TMP_DIR/repos/never-initialized"
write_config "$MISSING_REPO" "$REPO_ID"
if run_backup run >/dev/null 2>&1; then
  fail "backup run succeeded against a missing repository"
fi
[ ! -e "$MISSING_REPO/config" ] || fail "backup workflow initialized a missing repository"
echo "ok: missing repository fails without auto-initialization"

# --- strict config: unknown keys are rejected ----------------------
write_config "$REPO_B2" "$REPO_ID"
printf 'oci_repository=s3:https://example.invalid/bucket\n' >>"$TMP_DIR/backup-config"
if run_backup run >"$TMP_DIR/strict.out" 2>&1; then
  fail "backup run accepted an unknown (OCI) config key"
fi
grep -q "unknown key" "$TMP_DIR/strict.out" || fail "strict config rejection did not name the problem: $(cat "$TMP_DIR/strict.out")"
echo "ok: strict B2-only config parsing rejects unknown keys"

# --- staging-space preflight refuses before snapshot/upload --
write_config "$REPO_B2" "$REPO_ID"
SNAPSHOTS_BEFORE="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" "$RESTIC_BIN" -r "$REPO_B2" snapshots --json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')"
if PORTEMON_BACKUP_RESERVE_BYTES=2305843009213693951 run_backup run >"$TMP_DIR/space.out" 2>&1; then
  fail "backup run succeeded with an impossible staging reserve"
fi
grep -qi "insufficient free space" "$TMP_DIR/space.out" || fail "staging refusal did not explain itself: $(cat "$TMP_DIR/space.out")"
SNAPSHOTS_AFTER="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" "$RESTIC_BIN" -r "$REPO_B2" snapshots --json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')"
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
sleep 1
if PORTEMON_BACKUP_RESERVE_BYTES=2305843009213693951 run_backup run >"$TMP_DIR/lock.out" 2>&1; then
  kill "$LOCK_HOLDER" 2>/dev/null || true
  fail "backup run succeeded while the workflow lock was held"
fi
grep -q "another backup workflow run is in progress" "$TMP_DIR/lock.out" || fail "lock-held refusal did not name contention: $(cat "$TMP_DIR/lock.out")"
wait "$LOCK_HOLDER" 2>/dev/null || true
echo "ok: workflow lock contention refuses before the space preflight"

# --- maintain: retention and repository check ----------------------
write_config "$REPO_B2" "$REPO_ID"
PORTEMON_BACKUP_READ_DATA=1 run_backup maintain >/dev/null 2>&1 || fail "backup maintain failed"
echo "ok: maintain (forget + check --read-data) passes"

# --- status staleness ----------------------------------------------
# The mismatch/missing runs above recorded outcome=error, so
# status correctly fails until a success lands again.
run_backup run >/dev/null 2>&1 || fail "recovery backup run failed"
run_backup status >/dev/null || fail "status reported failure after a fresh success"
python3 - "$TMP_DIR/state/status/b2.json" <<'PY'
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
write_config "$REPO_B2" "$REPO_ID"
if run_backup_image_mode >"$TMP_DIR/img-nostate.out" 2>&1; then
  fail "image-mode run succeeded without PORTEMON_BACKUP_STATE_DIR"
fi
grep -q "PORTEMON_BACKUP_STATE_DIR is required in image mode" "$TMP_DIR/img-nostate.out" || fail "missing-state refusal did not name the problem: $(cat "$TMP_DIR/img-nostate.out")"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" >"$TMP_DIR/img-nostaging.out" 2>&1; then
  fail "image-mode run succeeded without PORTEMON_BACKUP_STAGING_DIR"
fi
grep -q "PORTEMON_BACKUP_STAGING_DIR is required in image mode" "$TMP_DIR/img-nostaging.out" || fail "missing-staging refusal did not name the problem: $(cat "$TMP_DIR/img-nostaging.out")"
mkdir -p "$TMP_DIR/data/state"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/data/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" >"$TMP_DIR/img-statedata.out" 2>&1; then
  fail "image-mode run succeeded with state inside the data tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-statedata.out" || fail "overlapping-state refusal did not name the problem: $(cat "$TMP_DIR/img-statedata.out")"
mkdir -p "$TMP_DIR/data/staging"
if run_backup_image_mode PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/data/staging" >"$TMP_DIR/img-stagingdata.out" 2>&1; then
  fail "image-mode run succeeded with staging inside the data tree"
fi
grep -q "separate from the data directory" "$TMP_DIR/img-stagingdata.out" || fail "overlapping-staging refusal did not name the problem: $(cat "$TMP_DIR/img-stagingdata.out")"
mkdir -p "$TMP_DIR/both"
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
SNAPSHOTS_BEFORE="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" "$RESTIC_BIN" -r "$REPO_B2" snapshots --json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')"
if env PORTEMON_MODE=development \
  PORTEMON_DATA_DIR="$TMP_DIR/data" \
  PORTEMON_BACKUP_CONFIG="$TMP_DIR/backup-config" \
  PORTEMON_SERVER_BIN="$TMP_DIR/bin/fake-snapshot" \
  PORTEMON_BACKUP_STATE_DIR="$TMP_DIR/state" \
  PORTEMON_BACKUP_STAGING_DIR="$TMP_DIR/staging" \
  PORTEMON_BACKUP_RESERVE_BYTES=268435456 \
  RESTIC_BIN="$RESTIC_BIN" \
  "$BACKUP" run >"$TMP_DIR/fake-snap.out" 2>&1; then
  fail "backup run accepted a symlinked snapshot database"
fi
grep -q "failed validation" "$TMP_DIR/fake-snap.out" || fail "symlinked snapshot refusal did not name validation: $(cat "$TMP_DIR/fake-snap.out")"
SNAPSHOTS_AFTER="$(RESTIC_PASSWORD_FILE="$TMP_DIR/credentials/b2-password" "$RESTIC_BIN" -r "$REPO_B2" snapshots --json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')"
[ "$SNAPSHOTS_BEFORE" = "$SNAPSHOTS_AFTER" ] || fail "symlinked snapshot was uploaded anyway"
grep -qx victim-db "$TMP_DIR/victim-db.txt" || fail "victim file modified through symlinked snapshot"
expect_status "symlink snapshot refusal" outcome error
expect_status "symlink snapshot refusal" error_code snapshot_failed
echo "ok: symlinked snapshot files are rejected before upload and record a failed run"

printf '\nall backup checks passed\n'
