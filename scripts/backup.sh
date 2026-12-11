#!/usr/bin/env bash
set -euo pipefail

# Optional provider-neutral restic backup workflow: take one
# consistent application snapshot, upload it to one encrypted
# restic repository, run retention maintenance, and record local
# status.
#
# The durable backup contract owned by the application is the
# verified local snapshot directory produced by its own
# `snapshot --output DIR` command (manifest + database, published
# atomically). This wrapper is only a convenience composition for
# operators who choose restic as their copy/encryption tool: the
# operator owns the destination, credentials, schedule, and
# retention, supplied entirely through the backup execution
# environment. Nothing here knows about any storage provider, and
# no backup secret is ever passed to the application container.
#
# Modes:
#   run       snapshot once, upload to the configured repository,
#             record status
#   maintain  retention/check for the configured repository
#   status    print the status record as JSON; nonzero when
#             stale or failed
#
# Configuration (all from the environment of the backup execution
# environment — there is no Portemon backup config file):
#   PORTEMON_DATA_DIR                  data directory (required)
#   PORTEMON_BACKUP_REPOSITORY_ID      expected restic repository
#                                      id (required for run/maintain;
#                                      verified with `restic cat
#                                      config` before any upload; a
#                                      missing repository is never
#                                      auto-initialized)
#   RESTIC_REPOSITORY or
#   RESTIC_REPOSITORY_FILE             restic-native repository
#                                      location (required)
#   RESTIC_PASSWORD_FILE /
#   RESTIC_PASSWORD_COMMAND / ...      restic-native password and
#                                      backend credentials, inherited
#                                      from the operator environment
#   PORTEMON_IMAGE xor
#   PORTEMON_SERVER_BIN                snapshot source: one-off
#                                      container from the image, or
#                                      a local binary (development)
#   PORTEMON_BACKUP_STATE_DIR /
#   PORTEMON_BACKUP_STAGING_DIR        scheduler-owned workflow
#                                      state / staging parent
#                                      (required in image mode)
#   PORTEMON_BACKUP_RESERVE_BYTES      staging free-space reserve
#   PORTEMON_BACKUP_READ_DATA          =1 forces `check --read-data`
#
# A local snapshot directory remains a complete backup with no
# restic at all: copy the completed directory with whatever tool
# the operator already trusts (NAS, SFTP, S3-compatible storage,
# their own second disk) and restore it with the image's
# `restore` command. Never copy the live database/WAL pair as a
# substitute for the verified snapshot.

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
# Snapshot run directories live under the staging parent
# (PORTEMON_BACKUP_STAGING_DIR) in image mode: a
# scheduler-controlled directory outside the app-owned data
# mount. Only its runs/ child is handed to the application
# identity (mode 0700, uid/gid 65532:65532) and mounted — into
# the one-off snapshot container only, at /snapshot — so the
# non-root image user can traverse and write it. The serving
# container never sees the staging parent, and the privileged
# scheduler never performs ownership changes or recursive
# operations inside the serving data tree.
# Binary/local mode defaults to the historical location under
# the data directory (single-principal developer use only).
#
# Workflow state (lock, status) is scheduler-owned and lives
# in PORTEMON_BACKUP_STATE_DIR, a separate directory outside
# both the data mount and the staging parent. In image mode
# both directories are REQUIRED and must already exist as
# real directories (no symlinks in any component); the
# workflow fails closed rather than falling back to the
# app-owned tree. An application compromise therefore cannot
# reach the scheduler's lock, status, or path components.
STATE_DIR_EXPLICIT="${PORTEMON_BACKUP_STATE_DIR:-}"
STATE_DIR="${PORTEMON_BACKUP_STATE_DIR:-$DATA_DIR/backup-staging}"
STATUS_DIR="$STATE_DIR/status"
STATUS_FILE="$STATUS_DIR/restic.json"
LOCK_FILE="$STATE_DIR/.backup-workflow.lock"
STAGING_DIR_EXPLICIT="${PORTEMON_BACKUP_STAGING_DIR:-}"
STAGING_DIR="${PORTEMON_BACKUP_STAGING_DIR:-$DATA_DIR/backup-staging}"
RUNS_DIR="$STAGING_DIR/runs"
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

# --- trusted-path validation (image mode) ---------------------------
# The scheduler may run privileged (root) on the host. Every
# host-side path it creates, chowns, reads, uploads, or prunes
# must therefore be rooted in scheduler-owned directories
# outside the app-writable data tree: an app-controlled
# symlink component must never redirect a privileged
# operation. These checks run before any lock, directory
# creation, or container invocation, and fail closed.
#
# Disjointness is judged on the resolved roots: the configured
# data directory may be reached through a host symlink alias,
# so it is canonicalized before comparison — an alias that
# resolves onto the state or staging tree overlaps and is
# refused. The scheduler roots themselves must be real
# directories with no symlink components, owned by the
# scheduler's own uid with no group/other access. This proves
# the configured layout under the supported privilege model; it
# does not (and cannot, from inside the wrapper) prove mount
# namespace separation against a hostile host administrator.

is_strict_dir() {
  python3 -c '
import os, stat, sys
path = os.path.normpath(sys.argv[1])
if not os.path.isabs(path):
    sys.exit(1)
try:
    st = os.lstat(path)
except OSError:
    sys.exit(1)
if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
    sys.exit(1)
if os.path.realpath(path) != path:
    sys.exit(1)
' "$1"
}

# canonical_dir prints the resolved path of an existing directory.
canonical_dir() {
  python3 -c '
import os, stat, sys
path = sys.argv[1]
if not os.path.isabs(path):
    sys.exit(1)
try:
    st = os.stat(path)
except OSError:
    sys.exit(1)
if not stat.S_ISDIR(st.st_mode):
    sys.exit(1)
print(os.path.realpath(path))
' "$1"
}

# is_scheduler_private_dir: a real directory owned by this
# process's effective uid with no group/other permissions.
is_scheduler_private_dir() {
  python3 -c '
import os, stat, sys
try:
    st = os.lstat(sys.argv[1])
except OSError:
    sys.exit(1)
if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
    sys.exit(1)
if st.st_uid != os.geteuid():
    sys.exit(1)
if stat.S_IMODE(st.st_mode) & 0o077:
    sys.exit(1)
' "$1"
}

paths_overlap() {
  python3 -c '
import os, sys
a, b = (os.path.normpath(p) for p in sys.argv[1:3])
try:
    common = os.path.commonpath([a, b])
except ValueError:
    sys.exit(1)
sys.exit(0 if common in (a, b) else 1)
' "$1" "$2"
}

validate_image_mode_paths() {
  case "$DATA_DIR" in
  /*) ;;
  *) fail "PORTEMON_DATA_DIR must be absolute" ;;
  esac
  [ -n "$STATE_DIR_EXPLICIT" ] ||
    fail "PORTEMON_BACKUP_STATE_DIR is required in image mode (scheduler-owned directory outside the data mount; refusing the app-owned fallback)"
  [ -n "$STAGING_DIR_EXPLICIT" ] ||
    fail "PORTEMON_BACKUP_STAGING_DIR is required in image mode (scheduler-controlled staging parent outside the data mount; refusing the app-owned fallback)"
  is_strict_dir "$STATE_DIR" ||
    fail "PORTEMON_BACKUP_STATE_DIR must be an existing real directory with no symlink components: $STATE_DIR"
  is_strict_dir "$STAGING_DIR" ||
    fail "PORTEMON_BACKUP_STAGING_DIR must be an existing real directory with no symlink components: $STAGING_DIR"
  # Resolve every root once, before any privileged operation,
  # and use the resolved forms consistently from here on.
  DATA_DIR="$(canonical_dir "$DATA_DIR")" ||
    fail "PORTEMON_DATA_DIR must be an existing directory: $DATA_DIR"
  STATE_DIR="$(canonical_dir "$STATE_DIR")" ||
    fail "PORTEMON_BACKUP_STATE_DIR must be an existing directory: $STATE_DIR"
  STAGING_DIR="$(canonical_dir "$STAGING_DIR")" ||
    fail "PORTEMON_BACKUP_STAGING_DIR must be an existing directory: $STAGING_DIR"
  ! paths_overlap "$DATA_DIR" "$STATE_DIR" ||
    fail "state directory must be separate from the data directory: $STATE_DIR"
  ! paths_overlap "$DATA_DIR" "$STAGING_DIR" ||
    fail "staging directory must be separate from the data directory: $STAGING_DIR"
  ! paths_overlap "$STATE_DIR" "$STAGING_DIR" ||
    fail "state and staging directories must be separate from each other: $STATE_DIR / $STAGING_DIR"
  # The roots the scheduler trusts must be its own and private:
  # an app-owned (or any foreign-owned, group/world-accessible)
  # directory is a misprovisioned scheduler root, refused
  # before the lock file or any staging content is created.
  is_scheduler_private_dir "$STATE_DIR" ||
    fail "PORTEMON_BACKUP_STATE_DIR must be owned by the backup scheduler uid $(id -u) with mode 0700 (no group/other access): $STATE_DIR"
  is_scheduler_private_dir "$STAGING_DIR" ||
    fail "PORTEMON_BACKUP_STAGING_DIR must be owned by the backup scheduler uid $(id -u) with mode 0700 (no group/other access): $STAGING_DIR"
  STATUS_DIR="$STATE_DIR/status"
  STATUS_FILE="$STATUS_DIR/restic.json"
  LOCK_FILE="$STATE_DIR/.backup-workflow.lock"
  RUNS_DIR="$STAGING_DIR/runs"
}

if [ -n "$IMAGE" ]; then
  validate_image_mode_paths
fi

# The repository identity and location come from the operator's
# own restic environment. This wrapper reads no credential files,
# injects no provider keys, and passes no scheduler secret to
# the application snapshot subprocess; restic picks up
# RESTIC_PASSWORD_FILE / RESTIC_PASSWORD_COMMAND and any
# backend credentials from its own environment.
require_restic_config() {
  [ -n "${PORTEMON_BACKUP_REPOSITORY_ID:-}" ] ||
    fail "PORTEMON_BACKUP_REPOSITORY_ID is required in the backup environment (the expected restic repository id, from 'restic cat config')"
  { [ -n "${RESTIC_REPOSITORY:-}" ] || [ -n "${RESTIC_REPOSITORY_FILE:-}" ]; } ||
    fail "restic repository is not configured: set RESTIC_REPOSITORY or RESTIC_REPOSITORY_FILE in the backup environment (see the restic documentation for the chosen backend)"
}

now_rfc3339() {
  date -u +%Y-%m-%dT%H:%M:%SZ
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
    "target": "restic",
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
# scheduler-controlled staging directory. In image mode the
# staging parent was validated above (scheduler-owned, outside
# the data mount, no symlink components, resolved); only this
# runs/ child is handed to the application image identity so the
# one-off snapshot container can write there. A root scheduler
# provisions it in one install -d operation (mode + owner
# together, never a chown through an app-controlled path); a
# scheduler already running as the app uid owns it directly.
# Any other non-root scheduler cannot share it — a provisioning
# error, reported as such. Binary mode keeps the historical
# single-owner directory under the data tree.
ensure_runs_dir() {
  if [ -n "$IMAGE" ]; then
    if [ -L "$RUNS_DIR" ]; then
      printf 'error: snapshot runs path is a symbolic link: %s\n' "$RUNS_DIR" >&2
      return 1
    fi
    if [ "$(id -u)" -eq 0 ]; then
      if ! install -d -m 0700 -o "$APP_IMAGE_UID" -g "$APP_IMAGE_GID" "$RUNS_DIR"; then
        printf 'error: cannot provision snapshot runs directory %s for uid %s:%s\n' "$RUNS_DIR" "$APP_IMAGE_UID" "$APP_IMAGE_GID" >&2
        return 1
      fi
      return 0
    fi
    if [ "$(id -u)" -eq "$APP_IMAGE_UID" ]; then
      install -d -m 0700 "$RUNS_DIR" || return 1
      return 0
    fi
    printf 'error: image-mode scheduler must run as root or uid %s to provision the snapshot runs directory %s (staging parent: %s)\n' "$APP_IMAGE_UID" "$RUNS_DIR" "$STAGING_DIR" >&2
    return 1
  fi
  if ! mkdir -p "$RUNS_DIR" 2>/dev/null; then
    printf 'error: cannot create snapshot runs directory %s\n' "$RUNS_DIR" >&2
    return 1
  fi
}

# snapshot_step OUTPUT_DIR runs the application's own snapshot
# command against the data mount. Binary mode executes the
# configured binary directly (the caller runs as the data owner);
# image mode runs the same CLI in a one-off container with the
# data directory bind-mounted at /data (live database + the
# maintenance lock it takes) and the app-owned runs/ child
# bind-mounted at /snapshot — the output mount exists only in
# this one-off container, never in the serving container, and
# the scheduler-owned staging parent itself is never mounted:
# its root-owned 0700 mode would make the mount root
# untraversable for the non-root image user, while the runs/
# child it contains is owned by that user. The Go snapshot
# accepts an arbitrary absolute output directory; its staging
# sibling is created inside the app-owned runs/ child. Image
# mode always uses the image's own numeric user (65532:65532) —
# never the scheduler's host uid — and no network: the snapshot
# needs only the mounted files. The scheduler may be privileged
# on the host (e.g. root) to read the snapshot files afterwards
# for upload (after validating they are the expected regular
# files), but it must never make the application CLI run as
# itself.
snapshot_step() {
  local output_dir="$1"
  if [ -n "$IMAGE" ]; then
    local container_output
    case "$output_dir" in
    "$RUNS_DIR"/*) container_output="/snapshot/${output_dir#"$RUNS_DIR"/}" ;;
    *) fail "snapshot output outside the staging runs directory: $output_dir" ;;
    esac
    timeout 300 "$CONTAINER_RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
      --cap-drop ALL --security-opt no-new-privileges --network none \
      -e "PORTEMON_MODE=$APP_MODE" \
      -e PORTEMON_DATA_DIR=/data \
      -v "$DATA_DIR:/data" \
      -v "$RUNS_DIR:/snapshot" \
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

# validate_snapshot_files proves RUN_DIR is a real directory
# holding exactly the expected regular files (never symlinks)
# before the privileged scheduler reads the manifest or hands
# paths to restic. The snapshot container has exited and the
# serving container has no staging mount, so nothing can swap
# the files between validation and upload.
validate_snapshot_files() {
  python3 -c '
import os, stat, sys
run_dir = sys.argv[1]
if os.path.islink(run_dir) or not os.path.isdir(run_dir):
    sys.exit(1)
for name in ("portemon.db", "manifest.json"):
    try:
        st = os.lstat(os.path.join(run_dir, name))
    except OSError:
        sys.exit(1)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        sys.exit(1)
' "$1"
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

# check_staging_space refuses a run when the staging
# filesystem cannot hold the retained snapshot copies (the
# live database plus its WAL, budgeted twice) and the
# configured emergency reserve. The staging parent is
# budgeted independently: it may live on a different
# filesystem than the data mount, and only that filesystem's
# free space can hold the snapshot copies the scheduler
# prunes and uploads. This is a guardrail evaluated under
# the workflow lock after the previous status is read, so a
# refusal is recorded as a failed attempt (preserving the
# last success) instead of silently leaving the previous
# success looking healthy. It is not a hard reservation: on
# a shared filesystem only isolation or quotas can guarantee
# the reserve. Maintenance applies the same reserve policy
# against the staging filesystem (check_maintain_space).
# Sets BACKUP_SPACE_ERROR_CODE and returns nonzero on refusal.
# The live database/WAL are lstat-checked as regular,
# non-symlink files before their sizes are trusted.
BACKUP_SPACE_ERROR_CODE="insufficient_space"
space_dir() {
  if [ -d "$STAGING_DIR" ]; then
    printf '%s' "$STAGING_DIR"
  else
    printf '%s' "$DATA_DIR"
  fi
}
check_staging_space() {
  local reserve_bytes required free_bytes db_bytes wal_bytes=0
  reserve_bytes="$(validate_backup_reserve)" || {
    BACKUP_SPACE_ERROR_CODE="invalid_reserve"
    return 1
  }
  BACKUP_SPACE_ERROR_CODE="insufficient_space"
  python3 -c '
import os, stat, sys
for path in sys.argv[1:]:
    try:
        st = os.lstat(path)
    except OSError:
        sys.exit(1)
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        sys.exit(1)
' "$DATA_DIR/portemon.db" || {
    printf 'error: database is not a regular file: %s\n' "$DATA_DIR/portemon.db" >&2
    return 1
  }
  db_bytes="$(file_size "$DATA_DIR/portemon.db")"
  if [ -e "$DATA_DIR/portemon.db-wal" ] || [ -L "$DATA_DIR/portemon.db-wal" ]; then
    python3 -c '
import os, stat, sys
st = os.lstat(sys.argv[1])
sys.exit(1 if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode) else 0)
' "$DATA_DIR/portemon.db-wal" || {
      printf 'error: WAL file is not a regular file: %s\n' "$DATA_DIR/portemon.db-wal" >&2
      return 1
    }
    wal_bytes="$(file_size "$DATA_DIR/portemon.db-wal")"
  fi
  required="$(python3 -c 'import sys; print((int(sys.argv[1]) + int(sys.argv[2])) * 2 + int(sys.argv[3]))' "$db_bytes" "$wal_bytes" "$reserve_bytes")"
  free_bytes="$(free_bytes_on "$(space_dir)")"
  if [ "$free_bytes" -lt "$required" ]; then
    printf 'error: insufficient free space for backup staging: free=%s required=%s (database=%s wal=%s reserve=%s)\n' "$free_bytes" "$required" "$db_bytes" "$wal_bytes" "$reserve_bytes" >&2
    return 1
  fi
  return 0
}

check_maintain_space() {
  local reserve_bytes free_bytes
  reserve_bytes="$(validate_backup_reserve)" || return 1
  free_bytes="$(free_bytes_on "$(space_dir)")"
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
  local seconds="$1"
  shift
  # --no-cache: restic keeps no persistent cache on this host,
  # so backup/maintenance cache growth cannot consume the
  # emergency reserve. Acceptable at this deployment's size.
  # The repository and every credential come from restic's own
  # environment, inherited untouched from the operator.
  timeout "$seconds" env \
    "GOMEMLIMIT=256MiB" \
    "$RESTIC_BIN" --no-cache "$@"
}

# verify_repository_identity; 0 ok, 10 mismatch, 11 check failed.
verify_repository_identity() {
  local expected config_out actual
  expected="$PORTEMON_BACKUP_REPOSITORY_ID"
  config_out="$(run_restic 120 cat config 2>/dev/null)" || return 11
  actual="$(printf '%s' "$config_out" | python3 -c 'import json, sys; print(json.load(sys.stdin).get("id", ""))' 2>/dev/null)" || return 11
  [ -n "$actual" ] || return 11
  [ "$actual" = "$expected" ] || return 10
  return 0
}

# upload_snapshot RUN_DIR HOST; prints the restic snapshot ID.
# Returns 10 identity mismatch, 11 repository check failed, 12 upload failed.
upload_snapshot() {
  local run_dir="$1" host="$2"
  validate_snapshot_files "$run_dir" || return 12
  verify_repository_identity || return $?
  local out_file
  out_file="$(mktemp "$STATE_DIR/.restic-backup.XXXXXX")" || return 12
  if ! run_restic 600 \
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
  [ -d "$RUNS_DIR" ] && [ ! -L "$RUNS_DIR" ] || return 0
  shopt -s nullglob
  local dirs=() entry clean
  for entry in "$RUNS_DIR"/*/; do
    clean="${entry%/}"
    [ -L "$clean" ] && continue
    [ -f "$clean/manifest.json" ] && [ ! -L "$clean/manifest.json" ] && dirs+=("$clean")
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
  service="$(read_status_field "$STATUS_FILE" service_id)"
  if [ -n "$service" ]; then
    printf '%s' "$service"
    return 0
  fi
  shopt -s nullglob
  local manifests=() manifest_path
  for manifest_path in "$RUNS_DIR"/*/manifest.json; do
    [ -L "${manifest_path%/*}" ] && continue
    [ -L "$manifest_path" ] && continue
    manifests+=("$manifest_path")
  done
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
  verify_repository_identity || return $?
  run_restic 1800 \
    forget --host "$host" --tag application --group-by host,tags \
    --keep-hourly 24 --keep-daily 7 --keep-weekly 4 --prune >/dev/null 2>&1 || return 12
  if [ "${PORTEMON_BACKUP_READ_DATA:-}" = "1" ] || [ "$(date -u +%u)" = "1" ]; then
    run_restic 1800 check --read-data >/dev/null 2>&1 || return 12
  else
    run_restic 1800 check >/dev/null 2>&1 || return 12
  fi
  return 0
}

print_status() {
  python3 - "$STATUS_FILE" <<'PY'
import json, sys

record = {
    "target": "restic",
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
    record["target"] = "restic"
print(json.dumps({"restic": record}))
PY
}

status_is_stale() {
  python3 - "$STATUS_FILE" <<'PY'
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
  require_restic_config
  acquire_workflow_lock
  mkdir -p "$STATUS_DIR"

  operation_id="$(date -u +%Y%m%dT%H%M%SZ)-$$-${RANDOM:-0}"
  run_dir="$RUNS_DIR/$operation_id"

  # Previous success facts, preserved across failures.
  prev_success="$(read_status_field "$STATUS_FILE" last_success_at)"
  prev_created="$(read_status_field "$STATUS_FILE" snapshot_created_at)"
  prev_snap="$(read_status_field "$STATUS_FILE" restic_snapshot_id)"
  prev_service="$(read_status_field "$STATUS_FILE" service_id)"

  attempt_at="$(now_rfc3339)"
  # Capacity preflight under the workflow lock, after the prior
  # status is read: a refusal records a failed attempt with a
  # stable reason (preserving the last success) and exits
  # nonzero before any snapshot or maintenance work starts.
  if ! ensure_runs_dir; then
    write_status_record "$STATUS_FILE" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot staging directory unavailable; no snapshot was taken"
  fi
  if ! check_staging_space; then
    write_status_record "$STATUS_FILE" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "$BACKUP_SPACE_ERROR_CODE" "$prev_service"
    fail "backup staging preflight failed; no snapshot was taken"
  fi
  if ! snapshot_step "$run_dir"; then
    write_status_record "$STATUS_FILE" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot step failed; no destination was updated as successful"
  fi
  if ! validate_snapshot_files "$run_dir"; then
    write_status_record "$STATUS_FILE" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot output failed validation (expected regular portemon.db and manifest.json); nothing was uploaded"
  fi

  manifest_path="$run_dir/manifest.json"
  service_id="$(manifest_field "$manifest_path" service_id 2>/dev/null || true)"
  snapshot_created="$(manifest_field "$manifest_path" created_at 2>/dev/null || true)"
  if [ -z "$service_id" ]; then
    write_status_record "$STATUS_FILE" "$attempt_at" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "snapshot_failed" "$prev_service"
    fail "snapshot manifest could not be read"
  fi
  host="portemon-$service_id"

  target_attempt="$(now_rfc3339)"
  snap_id="$(upload_snapshot "$run_dir" "$host")" && rc=0 || rc=$?
  if [ "$rc" -eq 0 ] && [ -n "$snap_id" ]; then
    write_status_record "$STATUS_FILE" "$target_attempt" \
      "$(now_rfc3339)" "$snapshot_created" "$snap_id" \
      "success" "" "$service_id"
  else
    write_status_record "$STATUS_FILE" "$target_attempt" \
      "$prev_success" "$prev_created" "$prev_snap" \
      "error" "$(error_code_for "$rc")" "$service_id"
    prune_local_runs
    exit 1
  fi

  prune_local_runs
  ;;
maintain)
  command -v "$RESTIC_BIN" >/dev/null 2>&1 || fail "restic binary not found: $RESTIC_BIN"
  require_restic_config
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
