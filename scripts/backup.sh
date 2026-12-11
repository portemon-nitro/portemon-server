#!/usr/bin/env bash
set -euo pipefail

# Backup workflow: one consistent snapshot uploaded to one
# encrypted restic repository in Backblaze B2, independent of the
# host, plus retention maintenance and local status reporting.
#
# The snapshot comes from the application itself: a one-off
# container from PORTEMON_IMAGE sharing the data mount (the
# deployment contract), or PORTEMON_SERVER_BIN for local use.
# Restic and B2 credentials stay in this backup execution
# environment, never in the application container.
#
# Modes:
#   run       snapshot once, upload to B2, record status
#   maintain  retention/check for the B2 repository
#   status    print the B2 status record as JSON; nonzero when
#             stale or failed
#
# Non-secret configuration (repository URL, expected repository ID,
# region, credential file locations) is read from the file named by
# PORTEMON_BACKUP_CONFIG (default /etc/portemon/backup-config) and
# parsed strictly: exactly the documented b2_* keys. Credential
# files hold the key ID, secret key, and repository password
# separately. Secrets are loaded only inside restic invocations
# and are never passed to the snapshot subprocess.

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

if [ "$#" -ne 1 ]; then
  printf 'usage: backup.sh <run|maintain|status>\n' >&2
  exit 2
fi
MODE="$1"
case "$MODE" in
run | maintain | status) ;;
*)
  printf 'usage: backup.sh <run|maintain|status>\n' >&2
  exit 2
  ;;
esac

DATA_DIR="${PORTEMON_DATA_DIR:-}"
[ -n "$DATA_DIR" ] || fail "PORTEMON_DATA_DIR is required"
CONFIG_FILE="${PORTEMON_BACKUP_CONFIG:-/etc/portemon/backup-config}"
# Snapshot run directories live under the app-owned data
# directory: the one-off application container (uid/gid
# 65532:65532, the image identity) writes the snapshot there.
RUNS_DIR="$DATA_DIR/backup-staging/runs"
# Workflow state (lock, status) is scheduler-owned. In image
# mode the scheduler provisions PORTEMON_BACKUP_STATE_DIR as
# its own directory (separate from the app-owned data mount);
# binary/local mode defaults to the historical shared location.
STATE_DIR="${PORTEMON_BACKUP_STATE_DIR:-$DATA_DIR/backup-staging}"
STATUS_DIR="$STATE_DIR/status"
LOCK_FILE="$STATE_DIR/.backup-workflow.lock"
APP_MODE="${PORTEMON_MODE:-production}"
RESTIC_BIN="${RESTIC_BIN:-restic}"
# Numeric identity of the application image (Dockerfile USER).
# Image-mode one-off containers always run as this user (the
# image default — never the scheduler's host uid).
APP_IMAGE_UID="65532"
APP_IMAGE_GID="65532"

# Snapshot source: either an explicit server binary
# (PORTEMON_SERVER_BIN, development/local use) or the application
# container image (PORTEMON_IMAGE, the deployment contract: a
# one-off CLI container sharing the data mount — no Docker socket
# inside the app container, no host-installed binary).
SERVER_BIN="${PORTEMON_SERVER_BIN:-}"
IMAGE="${PORTEMON_IMAGE:-}"
CONTAINER_RUNTIME="${PORTEMON_CONTAINER_RUNTIME:-docker}"

now_rfc3339() {
  date -u +%Y-%m-%dT%H:%M:%SZ
}

declare -A CFG=()

load_config() {
  [ -f "$CONFIG_FILE" ] || fail "backup config not found: $CONFIG_FILE"
  local line key value
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$line" in
    "" | \#*) continue ;;
    esac
    case "$line" in
    *=*) ;;
    *) fail "backup config line is not key=value: $line" ;;
    esac
    key="${line%%=*}"
    value="${line#*=}"
    case "$key" in
    b2_repository | b2_repository_id | b2_region | b2_key_id_file | b2_secret_key_file | b2_password_file)
      CFG["${key#b2_}"]="$value"
      ;;
    *)
      fail "backup config has unknown key: $key"
      ;;
    esac
  done <"$CONFIG_FILE"
  local suffix
  for suffix in repository repository_id region key_id_file secret_key_file password_file; do
    [ -n "${CFG[$suffix]:-}" ] || fail "backup config is missing b2_$suffix"
  done
}

cfg_get() {
  printf '%s' "${CFG[$1]:-}"
}

resolve_cred_file() {
  case "$1" in
  /*) printf '%s' "$1" ;;
  *)
    if [ -n "${CREDENTIALS_DIRECTORY:-}" ] && [ -f "$CREDENTIALS_DIRECTORY/$1" ]; then
      printf '%s' "$CREDENTIALS_DIRECTORY/$1"
    else
      printf '%s' "$1"
    fi
    ;;
  esac
}

read_status_field() {
  local file="$1" field="$2"
  [ -f "$file" ] || return 0
  python3 -c '
import json, sys
try:
    obj = json.load(open(sys.argv[1]))
except Exception:
    sys.exit(0)
value = obj.get(sys.argv[2])
print("" if value is None else value)
' "$file" "$field"
}

# write_status_record PATH ATTEMPT SUCCESS CREATED SNAP_ID OUTCOME ERROR_CODE SERVICE_ID
write_status_record() {
  mkdir -p "$STATUS_DIR"
  python3 -c '
import json, os, sys
path, attempt, success, created, snap_id, outcome, error_code, service_id = sys.argv[1:9]
record = {
    "target": "b2",
    "last_attempt_at": attempt or None,
    "last_success_at": success or None,
    "snapshot_created_at": created or None,
    "restic_snapshot_id": snap_id or None,
    "outcome": outcome,
    "error_code": error_code,
    "service_id": service_id or None,
}
tmp = path + ".tmp-" + str(os.getpid())
with open(tmp, "w") as handle:
    json.dump(record, handle)
    handle.write("\n")
os.replace(tmp, path)
' "$@"
}

acquire_workflow_lock() {
  command -v flock >/dev/null 2>&1 || fail "flock is required for the backup workflow lock"
  mkdir -p "$STATE_DIR"
  exec 9>"$LOCK_FILE"
  flock -n 9 || fail "another backup workflow run is in progress"
}

# ensure_runs_dir creates the snapshot-output parent under the
# app-owned data directory and, when the scheduler runs as
# root, hands it to the application image identity so the
# one-off container can write there. A non-root scheduler that
# is neither root nor the app uid cannot share this directory;
# that is a provisioning error, reported as such.
ensure_runs_dir() {
  if ! mkdir -p "$RUNS_DIR" 2>/dev/null; then
    printf 'error: cannot create snapshot runs directory %s (in image mode the scheduler must run as root or as uid %s to share the app-owned data directory; workflow state may live in PORTEMON_BACKUP_STATE_DIR)\n' "$RUNS_DIR" "$APP_IMAGE_UID" >&2
    return 1
  fi
  if [ -n "$IMAGE" ] && [ "$(id -u)" -eq 0 ]; then
    if ! chown "$APP_IMAGE_UID:$APP_IMAGE_GID" "$RUNS_DIR"; then
      printf 'error: cannot hand snapshot runs directory %s to uid %s:%s\n' "$RUNS_DIR" "$APP_IMAGE_UID" "$APP_IMAGE_GID" >&2
      return 1
    fi
  fi
}

# snapshot_step OUTPUT_DIR runs the application's own snapshot
# command against the data mount. Binary mode executes the
# configured binary directly (the caller runs as the data owner);
# image mode runs the same CLI in a one-off container with the
# data directory bind-mounted at /data and a read-only root
# filesystem. Image mode always uses the image's own numeric
# user (65532:65532) — never the scheduler's host uid — and no
# network: the snapshot needs only the mounted files. The
# scheduler may be privileged on the host (e.g. root) to read
# the app-owned snapshot files afterwards for upload, but it
# must never make the application CLI run as itself.
snapshot_step() {
  local output_dir="$1"
  if [ -n "$IMAGE" ]; then
    local container_output
    case "$output_dir" in
    "$DATA_DIR"/*) container_output="/data/${output_dir#"$DATA_DIR"/}" ;;
    *) fail "snapshot output outside the data directory: $output_dir" ;;
    esac
    timeout 300 "$CONTAINER_RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
      --cap-drop ALL --security-opt no-new-privileges --network none \
      -e "PORTEMON_MODE=$APP_MODE" \
      -e PORTEMON_DATA_DIR=/data \
      -v "$DATA_DIR:/data" \
      "$IMAGE" snapshot --output "$container_output"
  else
    [ -n "$SERVER_BIN" ] || fail "set PORTEMON_SERVER_BIN or PORTEMON_IMAGE for the snapshot step"
    timeout 300 env -i \
      "PATH=$PATH" \
      "PORTEMON_MODE=$APP_MODE" \
      "PORTEMON_DATA_DIR=$DATA_DIR" \
      "$SERVER_BIN" snapshot --output "$output_dir"
  fi
}

# validate_backup_reserve prints the configured emergency
# reserve (PORTEMON_BACKUP_RESERVE_BYTES, default 256 MiB) as a
# positive bounded decimal, or fails. The bound keeps the
# subsequent arithmetic far from overflow on any filesystem.
validate_backup_reserve() {
  local value="${PORTEMON_BACKUP_RESERVE_BYTES:-268435456}"
  if ! python3 -c '
import sys
value = sys.argv[1]
if not value.isdigit() or not (0 < int(value) <= 2305843009213693951):
    sys.exit(1)
' "$value"; then
    printf 'error: invalid PORTEMON_BACKUP_RESERVE_BYTES (want a positive bounded decimal): %s\n' "$value" >&2
    return 1
  fi
  printf '%s' "$value"
}

free_bytes_on() {
  python3 -c 'import os, sys; s = os.statvfs(sys.argv[1]); print(s.f_bavail * s.f_frsize)' "$1"
}

file_size() {
  stat -c %s "$1" 2>/dev/null || stat -f %z "$1"
}

# check_staging_space refuses a run when the data filesystem
# cannot hold the live database plus its WAL, a same-size
# snapshot copy, and the configured emergency reserve. This is
# a guardrail evaluated under the workflow lock after the
# previous status is read, so a refusal is recorded as a failed
# attempt (preserving the last success) instead of silently
# leaving the previous success looking healthy. It is not a
# hard reservation: on a shared filesystem only isolation or
# quotas can guarantee the reserve. Maintenance applies the
# same policy (check_maintain_space). Sets
# BACKUP_SPACE_ERROR_CODE and returns nonzero on refusal.
BACKUP_SPACE_ERROR_CODE="insufficient_space"
check_staging_space() {
  local reserve_bytes required free_bytes db_bytes wal_bytes=0
  reserve_bytes="$(validate_backup_reserve)" || {
    BACKUP_SPACE_ERROR_CODE="invalid_reserve"
    return 1
  }
  BACKUP_SPACE_ERROR_CODE="insufficient_space"
  [ -f "$DATA_DIR/portemon.db" ] || {
    printf 'error: database not found: %s\n' "$DATA_DIR/portemon.db" >&2
    return 1
  }
  db_bytes="$(file_size "$DATA_DIR/portemon.db")"
  if [ -f "$DATA_DIR/portemon.db-wal" ]; then
    wal_bytes="$(file_size "$DATA_DIR/portemon.db-wal")"
  fi
  required="$(python3 -c 'import sys; print((int(sys.argv[1]) + int(sys.argv[2])) * 2 + int(sys.argv[3]))' "$db_bytes" "$wal_bytes" "$reserve_bytes")"
  free_bytes="$(free_bytes_on "$DATA_DIR")"
  if [ "$free_bytes" -lt "$required" ]; then
    printf 'error: insufficient free space for backup staging: free=%s required=%s (database=%s wal=%s reserve=%s)\n' "$free_bytes" "$required" "$db_bytes" "$wal_bytes" "$reserve_bytes" >&2
    return 1
  fi
  return 0
}

check_maintain_space() {
  local reserve_bytes free_bytes
  reserve_bytes="$(validate_backup_reserve)" || return 1
  free_bytes="$(free_bytes_on "$DATA_DIR")"
  if [ "$free_bytes" -lt "$reserve_bytes" ]; then
    printf 'error: insufficient free space for backup maintenance: free=%s required=%s (reserve=%s)\n' "$free_bytes" "$reserve_bytes" "$reserve_bytes" >&2
    return 1
  fi
  return 0
}

manifest_field() {
  python3 -c '
import json, sys
obj = json.load(open(sys.argv[1]))
value = obj.get(sys.argv[2])
print("" if value is None else value)
' "$1" "$2"
}

run_restic() {
  local seconds="$1" repo="$2" password_file="$3" key_id="$4" secret_key="$5"
  shift 5
  # --no-cache: restic keeps no persistent cache on this host,
  # so backup/maintenance cache growth cannot consume the
  # emergency reserve. Acceptable at this deployment's size.
  timeout "$seconds" env \
    "GOMEMLIMIT=256MiB" \
    "RESTIC_REPOSITORY=$repo" \
    "RESTIC_PASSWORD_FILE=$password_file" \
    "AWS_ACCESS_KEY_ID=$key_id" \
    "AWS_SECRET_ACCESS_KEY=$secret_key" \
    "$RESTIC_BIN" --no-cache -r "$repo" "$@"
}

# Sets KEY_ID SECRET_KEY PASSWORD_FILE, or returns 11.
load_credentials() {
  PASSWORD_FILE="$(resolve_cred_file "$(cfg_get password_file)")"
  local key_file secret_file
  key_file="$(resolve_cred_file "$(cfg_get key_id_file)")"
  secret_file="$(resolve_cred_file "$(cfg_get secret_key_file)")"
  KEY_ID="$(cat "$key_file" 2>/dev/null)" || return 11
  SECRET_KEY="$(cat "$secret_file" 2>/dev/null)" || return 11
  [ -f "$PASSWORD_FILE" ] || return 11
  return 0
}

# verify_repository_identity REPO; 0 ok, 10 mismatch, 11 check failed.
verify_repository_identity() {
  local repo="$1"
  local expected config_out actual
  expected="$(cfg_get repository_id)"
  config_out="$(run_restic 120 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" cat config 2>/dev/null)" || return 11
  actual="$(printf '%s' "$config_out" | python3 -c 'import json, sys; print(json.load(sys.stdin).get("id", ""))' 2>/dev/null)" || return 11
  [ -n "$actual" ] || return 11
  [ "$actual" = "$expected" ] || return 10
  return 0
}

# upload_snapshot RUN_DIR HOST; prints the restic snapshot ID.
# Returns 10 identity mismatch, 11 repository check failed, 12 upload failed.
upload_snapshot() {
  local run_dir="$1" host="$2"
  local repo
  repo="$(cfg_get repository)"
  load_credentials || return 11
  verify_repository_identity "$repo" || return $?
  local out_file
  out_file="$(mktemp "$STATE_DIR/.restic-backup.XXXXXX")" || return 12
  if ! run_restic 600 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" \
    backup --json --host "$host" --tag application -- \
    "$run_dir/portemon.db" "$run_dir/manifest.json" >"$out_file" 2>/dev/null; then
    rm -f "$out_file"
    return 12
  fi
  local snap_id
  snap_id="$(python3 -c '
import json, sys
found = ""
for line in open(sys.argv[1]):
    line = line.strip()
    if not line:
        continue
    try:
        obj = json.loads(line)
    except json.JSONDecodeError:
        continue
    if isinstance(obj, dict) and obj.get("snapshot_id"):
        found = obj["snapshot_id"]
print(found)
' "$out_file")" || snap_id=""
  rm -f "$out_file"
  [ -n "$snap_id" ] || return 12
  printf '%s\n' "$snap_id"
  return 0
}

error_code_for() {
  case "$1" in
  10) printf 'repository_mismatch' ;;
  11) printf 'repository_check_failed' ;;
  *) printf 'upload_failed' ;;
  esac
}

prune_local_runs() {
  # A recorded restore may reference staging under the data
  # directory; keep everything while an operation is in flight.
  [ -e "$DATA_DIR/.restore-in-progress" ] && return 0
  shopt -s nullglob
  local dirs=() entry
  for entry in "$RUNS_DIR"/*/; do
    [ -f "$entry/manifest.json" ] && dirs+=("$entry")
  done
  shopt -u nullglob
  local count="${#dirs[@]}"
  local keep=2
  [ "$count" -gt "$keep" ] || return 0
  local i
  for ((i = 0; i < count - keep; i++)); do
    rm -rf "${dirs[i]}"
  done
}

derive_service_id() {
  local service
  service="$(read_status_field "$STATUS_DIR/b2.json" service_id)"
  if [ -n "$service" ]; then
    printf '%s' "$service"
    return 0
  fi
  shopt -s nullglob
  local manifests=("$RUNS_DIR"/*/manifest.json)
  shopt -u nullglob
  if [ "${#manifests[@]}" -gt 0 ]; then
    local last="${manifests[${#manifests[@]} - 1]}"
    service="$(manifest_field "$last" service_id 2>/dev/null || true)"
    if [ -n "$service" ]; then
      printf '%s' "$service"
      return 0
    fi
  fi
  return 1
}

maintain_repository() {
  local host="$1"
  local repo
  repo="$(cfg_get repository)"
  load_credentials || return 11
  verify_repository_identity "$repo" || return $?
  run_restic 1800 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" \
    forget --host "$host" --tag application --group-by host,tags \
    --keep-hourly 24 --keep-daily 7 --keep-weekly 4 --prune >/dev/null 2>&1 || return 12
  if [ "${PORTEMON_BACKUP_READ_DATA:-}" = "1" ] || [ "$(date -u +%u)" = "1" ]; then
    run_restic 1800 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" check --read-data >/dev/null 2>&1 || return 12
  else
    run_restic 1800 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" check >/dev/null 2>&1 || return 12
  fi
  return 0
}

print_status() {
  python3 - "$STATUS_DIR/b2.json" <<'PY'
import json, sys

record = {
    "target": "b2",
    "last_attempt_at": None,
    "last_success_at": None,
    "snapshot_created_at": None,
    "restic_snapshot_id": None,
    "outcome": "never_run",
    "error_code": "",
    "service_id": None,
}
try:
    with open(sys.argv[1]) as handle:
        stored = json.load(handle)
except (OSError, json.JSONDecodeError):
    stored = None
if isinstance(stored, dict):
    for key in record:
        if key in stored:
            record[key] = stored[key]
    record["target"] = "b2"
print(json.dumps({"b2": record}))
PY
}

status_is_stale() {
  python3 - "$STATUS_DIR/b2.json" <<'PY'
import datetime, json, sys

now = datetime.datetime.now(datetime.timezone.utc)
threshold = now - datetime.timedelta(hours=3)

def parse(value):
    if not isinstance(value, str) or not value:
        return None
    try:
        return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None

try:
    with open(sys.argv[1]) as handle:
        record = json.load(handle)
except (OSError, json.JSONDecodeError):
    record = {}
if not isinstance(record, dict):
    record = {}
success = parse(record.get("last_success_at"))
stale = success is None or success < threshold or record.get("outcome") != "success"
sys.exit(1 if stale else 0)
PY
}

case "$MODE" in
status)
  print_status
  if status_is_stale; then
    exit 0
  else
    exit 1
  fi
  ;;
run)
  command -v "$RESTIC_BIN" >/dev/null 2>&1 || fail "restic binary not found: $RESTIC_BIN"
  if [ -n "$IMAGE" ]; then
    command -v "$CONTAINER_RUNTIME" >/dev/null 2>&1 || fail "container runtime not found: $CONTAINER_RUNTIME"
  else
    [ -n "$SERVER_BIN" ] && [ -x "$SERVER_BIN" ] || fail "server binary not found: $SERVER_BIN (set PORTEMON_SERVER_BIN or PORTEMON_IMAGE)"
  fi
  load_config
  acquire_workflow_lock
  mkdir -p "$STATUS_DIR"

  operation_id="$(date -u +%Y%m%dT%H%M%SZ)-$$-${RANDOM:-0}"
  run_dir="$RUNS_DIR/$operation_id"

  # Previous success facts, preserved across failures.
  prev_success="$(read_status_field "$STATUS_DIR/b2.json" last_success_at)"
  prev_created="$(read_status_field "$STATUS_DIR/b2.json" snapshot_created_at)"
  prev_snap="$(read_status_field "$STATUS_DIR/b2.json" restic_snapshot_id)"
  prev_service="$(read_status_field "$STATUS_DIR/b2.json" service_id)"

  attempt_at="$(now_rfc3339)"
  # Capacity preflight under the workflow lock, after the prior
  # status is read: a refusal records a failed attempt with a
  # stable reason (preserving the last success) and exits
  # nonzero before any snapshot or maintenance work starts.
  if ! ensure_runs_dir; then
    write_status_record "$STATUS_DIR/b2.json" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot staging directory unavailable; no snapshot was taken"
  fi
  if ! check_staging_space; then
    write_status_record "$STATUS_DIR/b2.json" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "$BACKUP_SPACE_ERROR_CODE" "$prev_service"
    fail "backup staging preflight failed; no snapshot was taken"
  fi
  mkdir -p "$RUNS_DIR"
  if ! snapshot_step "$run_dir"; then
    write_status_record "$STATUS_DIR/b2.json" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot step failed; no destination was updated as successful"
  fi

  manifest_path="$run_dir/manifest.json"
  service_id="$(manifest_field "$manifest_path" service_id 2>/dev/null || true)"
  snapshot_created="$(manifest_field "$manifest_path" created_at 2>/dev/null || true)"
  if [ -z "$service_id" ]; then
    write_status_record "$STATUS_DIR/b2.json" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot manifest could not be read"
  fi
  host="portemon-$service_id"

  target_attempt="$(now_rfc3339)"
  snap_id="$(upload_snapshot "$run_dir" "$host")" && rc=0 || rc=$?
  if [ "$rc" -eq 0 ] && [ -n "$snap_id" ]; then
    write_status_record "$STATUS_DIR/b2.json" "$target_attempt" \
      "$(now_rfc3339)" "$snapshot_created" "$snap_id" \
      "success" "" "$service_id"
  else
    write_status_record "$STATUS_DIR/b2.json" "$target_attempt" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "$(error_code_for "$rc")" "$service_id"
    prune_local_runs
    exit 1
  fi

  prune_local_runs
  ;;
maintain)
  command -v "$RESTIC_BIN" >/dev/null 2>&1 || fail "restic binary not found: $RESTIC_BIN"
  load_config
  acquire_workflow_lock
  if ! check_maintain_space; then
    fail "backup maintenance preflight failed; no maintenance work was started"
  fi
  service_id="$(derive_service_id || true)"
  [ -n "$service_id" ] || fail "cannot derive the service identity for the retention group"
  host="portemon-$service_id"
  maintain_repository "$host"
  ;;
esac
