#!/usr/bin/env bash
set -euo pipefail

# Backup workflow: one consistent snapshot, uploaded independently to
# two encrypted restic repositories (OCI Object Storage and Backblaze
# B2), plus retention maintenance and local status reporting.
#
# Modes:
#   run       snapshot once, attempt both destinations, record status
#   maintain  retention/check per repository under the stable group
#   status    print per-destination JSON; nonzero when stale or failed
#
# Non-secret configuration (repository URLs, expected repository IDs,
# regions, credential file locations) is read from the file named by
# PORTEMON_BACKUP_CONFIG (default /etc/portemon/backup-config).
# Credential files hold the key ID, secret key, and repository
# password separately. Secrets are loaded only inside per-target
# restic invocations and are never passed to the snapshot subprocess.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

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
CONFIG_FILE="${PORTEMON_BACKUP_CONFIG:-${BACKUP_CONFIG:-${PORTEMON_BACKUP_CONFIG_FILE:-/etc/portemon/backup-config}}}"
STAGING_DIR="$DATA_DIR/backup-staging"
RUNS_DIR="$STAGING_DIR/runs"
STATUS_DIR="$STAGING_DIR/status"
LOCK_FILE="$STAGING_DIR/.backup-workflow.lock"
SNAPSHOT_USER="${PORTEMON_BACKUP_USER:-${BACKUP_USER:-portemon}}"
APP_MODE="${PORTEMON_MODE:-production}"
RESTIC_BIN="${RESTIC_BIN:-restic}"

SERVER_BIN="${PORTEMON_SERVER_BIN:-${SERVER_BIN:-${PORTEMON_BIN:-}}}"
if [ -z "$SERVER_BIN" ]; then
  if [ -x /opt/portemon/current/portemon-server ]; then
    SERVER_BIN=/opt/portemon/current/portemon-server
  elif [ -x "$ROOT/dist/portemon-server" ]; then
    SERVER_BIN="$ROOT/dist/portemon-server"
  else
    SERVER_BIN=/opt/portemon/current/portemon-server
  fi
fi

now_rfc3339() {
  date -u +%Y-%m-%dT%H:%M:%SZ
}

run_mount_guard() {
  if [ -x "$SCRIPT_DIR/require-data-volume.sh" ]; then
    "$SCRIPT_DIR/require-data-volume.sh"
  elif [ -x /usr/local/lib/portemon/require-data-volume.sh ]; then
    /usr/local/lib/portemon/require-data-volume.sh
  else
    fail "data volume guard not found"
  fi
}

declare -A CFG=()

load_config() {
  [ -f "$CONFIG_FILE" ] || fail "backup config not found: $CONFIG_FILE"
  local line key value target rest
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%$'\r'}"
    case "$line" in
    "" | \#*) continue ;;
    esac
    case "$line" in
    *=*) ;;
    *) continue ;;
    esac
    key="${line%%=*}"
    value="${line#*=}"
    target="${key%%_*}"
    rest="${key#*_}"
    CFG["$target.$rest"]="$value"
  done <"$CONFIG_FILE"
  local t
  for t in oci b2; do
    local suffix
    for suffix in repository repository_id region key_id_file secret_key_file password_file; do
      [ -n "${CFG["$t.$suffix"]:-}" ] || fail "backup config is missing $t.$suffix"
    done
  done
}

cfg_get() {
  printf '%s' "${CFG["$1.$2"]:-}"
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

# write_status_record PATH TARGET ATTEMPT SUCCESS CREATED SNAP_ID OUTCOME ERROR_CODE SERVICE_ID
write_status_record() {
  mkdir -p "$STATUS_DIR"
  python3 -c '
import json, os, sys
path, target, attempt, success, created, snap_id, outcome, error_code, service_id = sys.argv[1:10]
record = {
    "target": target,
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
  mkdir -p "$STAGING_DIR"
  exec 9>"$LOCK_FILE"
  flock -n 9 || fail "another backup workflow run is in progress"
}

snapshot_as_service_user() {
  local output_dir="$1"
  mkdir -p "$RUNS_DIR"
  local -a cmd=(
    env -i
    "PATH=$PATH"
    "PORTEMON_MODE=$APP_MODE"
    "PORTEMON_DATA_DIR=$DATA_DIR"
    "$SERVER_BIN" snapshot --output "$output_dir"
  )
  if [ "$(id -u)" -eq 0 ] && [ "$SNAPSHOT_USER" != "root" ] && [ "$SNAPSHOT_USER" != "$(id -un)" ]; then
    id "$SNAPSHOT_USER" >/dev/null 2>&1 || fail "snapshot user does not exist: $SNAPSHOT_USER"
    command -v runuser >/dev/null 2>&1 || fail "runuser is required to run the snapshot step as $SNAPSHOT_USER"
    chown "$SNAPSHOT_USER" "$STAGING_DIR" "$RUNS_DIR" 2>/dev/null || true
    timeout 300 runuser -u "$SNAPSHOT_USER" -- "${cmd[@]}"
  else
    timeout 300 "${cmd[@]}"
  fi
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
  timeout "$seconds" env \
    "RESTIC_REPOSITORY=$repo" \
    "RESTIC_PASSWORD_FILE=$password_file" \
    "AWS_ACCESS_KEY_ID=$key_id" \
    "AWS_SECRET_ACCESS_KEY=$secret_key" \
    "$RESTIC_BIN" -r "$repo" "$@"
}

# load_target_credentials TARGET; sets KEY_ID SECRET_KEY PASSWORD_FILE, or returns 11.
load_target_credentials() {
  local target="$1"
  PASSWORD_FILE="$(resolve_cred_file "$(cfg_get "$target" password_file)")"
  local key_file secret_file
  key_file="$(resolve_cred_file "$(cfg_get "$target" key_id_file)")"
  secret_file="$(resolve_cred_file "$(cfg_get "$target" secret_key_file)")"
  KEY_ID="$(cat "$key_file" 2>/dev/null)" || return 11
  SECRET_KEY="$(cat "$secret_file" 2>/dev/null)" || return 11
  [ -f "$PASSWORD_FILE" ] || return 11
  return 0
}

# verify_repository_identity TARGET REPO; 0 ok, 10 mismatch, 11 check failed.
verify_repository_identity() {
  local target="$1" repo="$2"
  local expected config_out actual
  expected="$(cfg_get "$target" repository_id)"
  config_out="$(run_restic 120 "$repo" "$PASSWORD_FILE" "$KEY_ID" "$SECRET_KEY" cat config 2>/dev/null)" || return 11
  actual="$(printf '%s' "$config_out" | python3 -c 'import json, sys; print(json.load(sys.stdin).get("id", ""))' 2>/dev/null)" || return 11
  [ -n "$actual" ] || return 11
  [ "$actual" = "$expected" ] || return 10
  return 0
}

# upload_target TARGET RUN_DIR HOST; prints the restic snapshot ID.
# Returns 10 identity mismatch, 11 repository check failed, 12 upload failed.
upload_target() {
  local target="$1" run_dir="$2" host="$3"
  local repo
  repo="$(cfg_get "$target" repository)"
  load_target_credentials "$target" || return 11
  verify_repository_identity "$target" "$repo" || return $?
  local out_file
  out_file="$(mktemp "$STAGING_DIR/.restic-backup.XXXXXX")" || return 12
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
  # A recorded restore may reference staging under the data directory;
  # keep everything while an operation is in flight.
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
  local target service
  for target in oci b2; do
    service="$(read_status_field "$STATUS_DIR/$target.json" service_id)"
    if [ -n "$service" ]; then
      printf '%s' "$service"
      return 0
    fi
  done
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

maintain_target() {
  local target="$1" host="$2"
  local repo
  repo="$(cfg_get "$target" repository)"
  load_target_credentials "$target" || return 11
  verify_repository_identity "$target" "$repo" || return $?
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
  python3 - "$STATUS_DIR" <<'PY'
import json, os, sys

status_dir = sys.argv[1]

def load(target):
    path = os.path.join(status_dir, target + ".json")
    record = {
        "target": target,
        "last_attempt_at": None,
        "last_success_at": None,
        "snapshot_created_at": None,
        "restic_snapshot_id": None,
        "outcome": "never_run",
        "error_code": "",
        "service_id": None,
    }
    try:
        with open(path) as handle:
            stored = json.load(handle)
    except (OSError, json.JSONDecodeError):
        return record
    if isinstance(stored, dict):
        for key in record:
            if key in stored:
                record[key] = stored[key]
        record["target"] = target
    return record

print(json.dumps({"oci": load("oci"), "b2": load("b2")}))
PY
}

status_is_stale() {
  python3 - "$STATUS_DIR" <<'PY'
import datetime, json, os, sys

status_dir = sys.argv[1]
now = datetime.datetime.now(datetime.timezone.utc)
threshold = now - datetime.timedelta(hours=3)

def parse(value):
    if not isinstance(value, str) or not value:
        return None
    try:
        return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None

def load(target):
    path = os.path.join(status_dir, target + ".json")
    try:
        with open(path) as handle:
            obj = json.load(handle)
    except (OSError, json.JSONDecodeError):
        return {}
    return obj if isinstance(obj, dict) else {}

stale = False
for target in ("oci", "b2"):
    record = load(target)
    success = parse(record.get("last_success_at"))
    if success is None or success < threshold:
        stale = True
    if record.get("outcome") != "success":
        stale = True
sys.exit(1 if stale else 0)
PY
}

run_mount_guard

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
  [ -x "$SERVER_BIN" ] || fail "server binary not found: $SERVER_BIN"
  load_config
  acquire_workflow_lock
  mkdir -p "$RUNS_DIR" "$STATUS_DIR"

  operation_id="$(date -u +%Y%m%dT%H%M%SZ)-$$-${RANDOM:-0}"
  run_dir="$RUNS_DIR/$operation_id"

  # Previous per-target success facts, preserved across failures.
  declare -A PREV_SUCCESS=() PREV_CREATED=() PREV_SNAP=() PREV_SERVICE=()
  for t in oci b2; do
    PREV_SUCCESS[$t]="$(read_status_field "$STATUS_DIR/$t.json" last_success_at)"
    PREV_CREATED[$t]="$(read_status_field "$STATUS_DIR/$t.json" snapshot_created_at)"
    PREV_SNAP[$t]="$(read_status_field "$STATUS_DIR/$t.json" restic_snapshot_id)"
    PREV_SERVICE[$t]="$(read_status_field "$STATUS_DIR/$t.json" service_id)"
  done

  attempt_at="$(now_rfc3339)"
  if ! snapshot_as_service_user "$run_dir"; then
    for t in oci b2; do
      write_status_record "$STATUS_DIR/$t.json" "$t" "$attempt_at" \
        "${PREV_SUCCESS[$t]}" "${PREV_CREATED[$t]}" "${PREV_SNAP[$t]}" \
        "error" "snapshot_failed" "${PREV_SERVICE[$t]}"
    done
    fail "snapshot step failed; no destination was updated as successful"
  fi

  manifest_path="$run_dir/manifest.json"
  service_id="$(manifest_field "$manifest_path" service_id 2>/dev/null || true)"
  snapshot_created="$(manifest_field "$manifest_path" created_at 2>/dev/null || true)"
  if [ -z "$service_id" ]; then
    for t in oci b2; do
      write_status_record "$STATUS_DIR/$t.json" "$t" "$attempt_at" \
        "${PREV_SUCCESS[$t]}" "${PREV_CREATED[$t]}" "${PREV_SNAP[$t]}" \
        "error" "snapshot_failed" "${PREV_SERVICE[$t]}"
    done
    fail "snapshot manifest could not be read"
  fi
  host="portemon-$service_id"

  overall=0
  for t in oci b2; do
    target_attempt="$(now_rfc3339)"
    snap_id="$(upload_target "$t" "$run_dir" "$host")" && rc=0 || rc=$?
    if [ "$rc" -eq 0 ] && [ -n "$snap_id" ]; then
      write_status_record "$STATUS_DIR/$t.json" "$t" "$target_attempt" \
        "$(now_rfc3339)" "$snapshot_created" "$snap_id" \
        "success" "" "$service_id"
    else
      overall=1
      write_status_record "$STATUS_DIR/$t.json" "$t" "$target_attempt" \
        "${PREV_SUCCESS[$t]}" "${PREV_CREATED[$t]}" "${PREV_SNAP[$t]}" \
        "error" "$(error_code_for "$rc")" "$service_id"
    fi
  done

  prune_local_runs
  exit "$overall"
  ;;
maintain)
  command -v "$RESTIC_BIN" >/dev/null 2>&1 || fail "restic binary not found: $RESTIC_BIN"
  load_config
  acquire_workflow_lock
  service_id="$(derive_service_id || true)"
  [ -n "$service_id" ] || fail "cannot derive the service identity for the retention group"
  host="portemon-$service_id"
  overall=0
  for t in oci b2; do
    maintain_target "$t" "$host" || overall=1
  done
  exit "$overall"
  ;;
esac
