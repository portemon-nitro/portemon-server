#!/usr/bin/env bash
set -euo pipefail

# Smoke-test a built portemon-server image end to end under the
# production ownership contract: the data directory is mode 0700
# owned by the image's numeric user (65532:65532), production
# mode init/serve on a read-only root filesystem, a non-root
# snapshot taken while serving, the full backup composition
# (scripts/backup.sh as the privileged scheduler: root-owned
# staging parent, only the app-owned runs/ child mounted into
# the one-off snapshot container, upload to a local restic
# repository configured through restic's native environment),
# db-check of the snapshot, restore of the restic-restored
# snapshot through scripts/restore.sh, and a clean SIGTERM
# stop. Usage: image-smoke.sh IMAGE
#
# EXPECTED_VERSION / EXPECTED_COMMIT, when set, are asserted
# against /v1/info build identity.
#
# The runtime is ${CONTAINER_RUNTIME:-docker}. Provisioning the
# 0700 app-owned directory needs chown rights: run as root or
# with passwordless sudo (what CI exercises). There is no
# permissive fallback — a runtime that cannot provision the
# real UID cannot prove the production ownership contract, so
# the smoke fails closed instead.

IMAGE="${1:-}"
[ -n "$IMAGE" ] || {
  printf 'usage: image-smoke.sh IMAGE\n' >&2
  exit 2
}
RUNTIME="${CONTAINER_RUNTIME:-docker}"
command -v "$RUNTIME" >/dev/null 2>&1 || {
  printf 'error: container runtime %q not found\n' "$RUNTIME" >&2
  exit 1
}
command -v curl >/dev/null 2>&1 || {
  printf 'error: curl is required\n' >&2
  exit 1
}
RESTIC_BIN_PATH="$(command -v restic || true)"
# Prefer the real pinned binary over a mise shim: the shim
# resolves tools under the caller's HOME, which is wrong when
# the backup workflow runs as the root scheduler via sudo.
if command -v mise >/dev/null 2>&1; then
  MISE_RESTIC_PATH="$(mise which restic 2>/dev/null || true)"
  if [ -n "$MISE_RESTIC_PATH" ] && [ -x "$MISE_RESTIC_PATH" ]; then
    RESTIC_BIN_PATH="$MISE_RESTIC_PATH"
  fi
  unset MISE_RESTIC_PATH
fi
[ -n "$RESTIC_BIN_PATH" ] || {
  printf 'error: restic is required for the backup composition check (the pinned tool comes from mise: mise run bootstrap)\n' >&2
  exit 1
}
SCRIPT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

APP_UID=65532
APP_GID=65532

printf '== image identity ==\n'
IMAGE_USER="$("$RUNTIME" image inspect -f '{{.Config.User}}' "$IMAGE")"
[ "$IMAGE_USER" = "$APP_UID:$APP_GID" ] || {
  printf 'error: image user = %q, want %q\n' "$IMAGE_USER" "$APP_UID:$APP_GID" >&2
  exit 1
}
printf 'image user %s OK\n' "$IMAGE_USER"

CONTAINER_NAME="portemon-smoke-$$"
SUDO=""
TMP_DIR="$(mktemp -d)"
DATA_DIR="$TMP_DIR/data"

cleanup() {
  "$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  if [ -n "$SUDO" ]; then
    "$SUDO" rm -rf "$TMP_DIR" >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR" 2>/dev/null || true
}
trap cleanup EXIT

# Provision the data directory in one privileged operation:
# mode and ownership are set together, before any use, so the
# unprivileged runner never chmods a directory it no longer owns.
if [ "$(id -u)" -eq 0 ]; then
  install -d -m 0700 -o "$APP_UID" -g "$APP_GID" "$DATA_DIR"
elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  SUDO=sudo
  "$SUDO" install -d -m 0700 -o "$APP_UID" -g "$APP_GID" "$DATA_DIR"
else
  printf 'error: provisioning %s mode 0700 owned by %s:%s requires root or passwordless sudo; refusing a permissive fallback\n' "$DATA_DIR" "$APP_UID" "$APP_GID" >&2
  exit 1
fi

stat_with_priv() {
  if [ -n "$SUDO" ]; then
    "$SUDO" stat "$@"
  else
    stat "$@"
  fi
}
owner_mode="$(stat_with_priv -c '%u:%g:%a' "$DATA_DIR")"
[ "$owner_mode" = "$APP_UID:$APP_GID:700" ] || {
  printf 'error: data directory owner:mode = %q, want %q\n' "$owner_mode" "$APP_UID:$APP_GID:700" >&2
  exit 1
}

# Run a command as the privileged scheduler (root): directly
# when the smoke itself runs as root, via the passwordless sudo
# the data-directory provisioning already required otherwise.
run_as_scheduler() {
  if [ -n "$SUDO" ]; then
    "$SUDO" "$@"
  else
    "$@"
  fi
}

# Provision a scheduler-owned private directory (mode + owner
# together, before any use).
install_scheduler_dir() {
  if [ -n "$SUDO" ]; then
    "$SUDO" install -d -m 0700 -o 0 -g 0 "$1"
  else
    install -d -m 0700 -o 0 -g 0 "$1"
  fi
}

run_once() {
  "$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
    --cap-drop ALL --security-opt no-new-privileges --network none \
    -e PORTEMON_MODE=production \
    -v "$DATA_DIR:/data" \
    "$IMAGE" "$@"
}

serve_container() {
  "$RUNTIME" run -d --name "$CONTAINER_NAME" --read-only --tmpfs /tmp:size=64m \
    --cap-drop ALL --security-opt no-new-privileges \
    -e PORTEMON_MODE=production \
    -e PORTEMON_LISTEN=0.0.0.0:8080 \
    -p 127.0.0.1:18080:8080 \
    -v "$DATA_DIR:/data" \
    "$IMAGE" serve >/dev/null
  ready=0
  for _ in $(seq 1 60); do
    if curl -fsS "http://127.0.0.1:18080/readyz" >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 0.5
  done
  [ "$ready" -eq 1 ] || {
    printf 'error: server did not become ready\n' >&2
    "$RUNTIME" logs "$CONTAINER_NAME" >&2 || true
    exit 1
  }
}

stop_container() {
  "$RUNTIME" stop -t 10 "$CONTAINER_NAME" >/dev/null
  exit_code="$("$RUNTIME" inspect -f '{{.State.ExitCode}}' "$CONTAINER_NAME")"
  [ "$exit_code" = "0" ] || {
    printf 'error: container exit code after SIGTERM = %s, want 0\n' "$exit_code" >&2
    exit 1
  }
  "$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null
}

printf '== version ==\n'
run_once version
printf '== init (production mode, mode-0700 app-owned directory) ==\n'
run_once init

printf '== serve (production mode, read-only root, non-root user) ==\n'
serve_container
curl -fsS "http://127.0.0.1:18080/v1/info" >"$TMP_DIR/info.json"
if [ -n "${EXPECTED_VERSION:-}" ] || [ -n "${EXPECTED_COMMIT:-}" ]; then
  python3 - "$TMP_DIR/info.json" "${EXPECTED_VERSION:-}" "${EXPECTED_COMMIT:-}" <<'PY'
import json, sys
info = json.load(open(sys.argv[1]))
want_version, want_commit = sys.argv[2], sys.argv[3]
build = info.get("build", {})
if want_version and build.get("version") != want_version:
    print(f"error: /v1/info build.version = {build.get('version')!r}, want {want_version!r}", file=sys.stderr)
    sys.exit(1)
if want_commit and build.get("commit") != want_commit:
    print(f"error: /v1/info build.commit = {build.get('commit')!r}, want {want_commit!r}", file=sys.stderr)
    sys.exit(1)
PY
fi
printf 'readyz and info OK\n'

printf '== snapshot while serving ==\n'
run_once snapshot --output /data/smoke-snapshot

# The production backup composition, exercised for real while
# the service is serving: the privileged scheduler owns a
# mode-0700 state directory and staging parent; backup.sh
# provisions only the app-owned runs/ child of the parent and
# mounts just that child into the one-off snapshot container
# (the root-owned parent is never mounted, so the non-root
# image user can traverse the mount). The completed snapshot
# is uploaded to a local restic repository configured only
# through restic's native environment — no cloud account, no
# provider credentials, no Portemon backup config file.
printf '== backup workflow (two-mount snapshot via backup.sh, local restic) ==\n'
BACKUP_STATE_DIR="$TMP_DIR/backup-state"
BACKUP_STAGING_DIR="$TMP_DIR/backup-staging"
BACKUP_REPO="$TMP_DIR/repos/local"
BACKUP_PASSWORD_FILE="$TMP_DIR/credentials/restic-password"
mkdir -p "$TMP_DIR/repos" "$TMP_DIR/credentials"
printf 'smoke-restic-repository-password\n' >"$BACKUP_PASSWORD_FILE"
chmod 0600 "$BACKUP_PASSWORD_FILE"
RESTIC_PASSWORD_FILE="$BACKUP_PASSWORD_FILE" "$RESTIC_BIN_PATH" -r "$BACKUP_REPO" init >/dev/null 2>&1 || {
  printf 'error: restic init for the local smoke repository failed\n' >&2
  exit 1
}
BACKUP_REPO_ID="$(RESTIC_PASSWORD_FILE="$BACKUP_PASSWORD_FILE" "$RESTIC_BIN_PATH" -r "$BACKUP_REPO" cat config 2>/dev/null | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
[ -n "$BACKUP_REPO_ID" ] || {
  printf 'error: could not read the smoke repository id\n' >&2
  exit 1
}
install_scheduler_dir "$BACKUP_STATE_DIR"
install_scheduler_dir "$BACKUP_STAGING_DIR"
# One scheduler invocation/environment reused for run and
# status: status is the public consumer boundary (it wraps
# the flat on-disk record in {"restic": {...}} on stdout);
# reading the private status file directly would conflate
# the two representations.
run_backup_workflow() {
  run_as_scheduler env \
    "PATH=$PATH" \
    "HOME=$TMP_DIR" \
    PORTEMON_MODE=production \
    "PORTEMON_DATA_DIR=$DATA_DIR" \
    "PORTEMON_IMAGE=$IMAGE" \
    "PORTEMON_CONTAINER_RUNTIME=$RUNTIME" \
    "PORTEMON_BACKUP_STATE_DIR=$BACKUP_STATE_DIR" \
    "PORTEMON_BACKUP_STAGING_DIR=$BACKUP_STAGING_DIR" \
    "PORTEMON_BACKUP_REPOSITORY_ID=$BACKUP_REPO_ID" \
    PORTEMON_BACKUP_RESERVE_BYTES=268435456 \
    "RESTIC_BIN=$RESTIC_BIN_PATH" \
    "RESTIC_REPOSITORY=$BACKUP_REPO" \
    "RESTIC_PASSWORD_FILE=$BACKUP_PASSWORD_FILE" \
    "$SCRIPT_ROOT/scripts/backup.sh" "$@"
}
run_backup_workflow run || {
  printf 'error: backup.sh run (image mode, root scheduler) failed\n' >&2
  exit 1
}
BACKUP_STATUS=""
BACKUP_STATUS="$(run_backup_workflow status)" || {
  printf 'error: backup.sh status (image mode, root scheduler) failed: %s\n' "$BACKUP_STATUS" >&2
  exit 1
}
BACKUP_SNAP_ID="$(printf '%s' "$BACKUP_STATUS" | python3 -c '
import json, sys
record = json.load(sys.stdin)["restic"]
assert record["target"] == "restic", record
assert record["outcome"] == "success", record
assert record["restic_snapshot_id"], record
print(record["restic_snapshot_id"])
')" || {
  printf 'error: backup status record is not a success: %s\n' "$BACKUP_STATUS" >&2
  exit 1
}
BACKUP_MANIFEST="$(run_as_scheduler find "$BACKUP_STAGING_DIR/runs" -name manifest.json | head -n 1)"
[ -n "$BACKUP_MANIFEST" ] || {
  printf 'error: backup snapshot manifest missing under the staging runs directory\n' >&2
  exit 1
}
# The staging parent stays scheduler-owned and private: the
# fix for the mount composition must never be a widened mode.
STAGING_STAT="$(stat_with_priv -c '%u:%g:%a' "$BACKUP_STAGING_DIR")"
[ "$STAGING_STAT" = "0:0:700" ] || {
  printf 'error: staging parent owner:mode = %q, want %q\n' "$STAGING_STAT" "0:0:700" >&2
  exit 1
}
# The serving container must not see the scheduler directories.
SERVE_MOUNTS="$("$RUNTIME" inspect -f '{{range .Mounts}}{{.Source}} {{end}}' "$CONTAINER_NAME")"
case "$SERVE_MOUNTS" in
*"$BACKUP_STAGING_DIR"* | *"$BACKUP_STATE_DIR"*)
  printf 'error: serving container mounts a scheduler backup directory: %s\n' "$SERVE_MOUNTS" >&2
  exit 1
  ;;
esac
printf 'backup workflow composition OK (snapshot %s uploaded to the local repository)\n' "$BACKUP_SNAP_ID"

printf '== clean SIGTERM shutdown ==\n'
stop_container

printf '== db-check via one-off command ==\n'
"$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges --network none \
  -e PORTEMON_MODE=production \
  -v "$DATA_DIR/smoke-snapshot:/data" \
  "$IMAGE" db-check

printf '== migrate (no-op on current schema) ==\n'
run_once migrate

# Restore the snapshot the backup workflow uploaded: restic
# restores it to independent scratch storage, the restored
# tree is handed to the image identity (modes preserved, never
# widened), db-check proves it as a data directory, and
# scripts/restore.sh installs it onto the data mount. Serving
# again must preserve the service identity and rotate the
# recovery epoch.
SERVICE_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["service_id"])' "$TMP_DIR/info.json")"
EPOCH_BEFORE="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["recovery_epoch"])' "$TMP_DIR/info.json")"
printf '== restore restic-restored snapshot and restart ==\n'
RESTORE_SCRATCH="$TMP_DIR/restored"
run_as_scheduler env \
  "RESTIC_PASSWORD_FILE=$BACKUP_PASSWORD_FILE" \
  "$RESTIC_BIN_PATH" -r "$BACKUP_REPO" restore "$BACKUP_SNAP_ID" --target "$RESTORE_SCRATCH" >/dev/null || {
    printf 'error: restic restore of the backup snapshot failed\n' >&2
    exit 1
  }
RESTORED_SNAP_DIR="$(run_as_scheduler find "$RESTORE_SCRATCH" -name manifest.json -exec dirname {} \; | head -n 1)"
[ -n "$RESTORED_SNAP_DIR" ] || {
  printf 'error: restored snapshot layout unexpected (no manifest.json under %s)\n' "$RESTORE_SCRATCH" >&2
  exit 1
}
run_as_scheduler chown -R "$APP_UID:$APP_GID" "$RESTORED_SNAP_DIR"
"$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges --network none \
  -e PORTEMON_MODE=production \
  -v "$RESTORED_SNAP_DIR:/data" \
  "$IMAGE" db-check
PORTEMON_IMAGE="$IMAGE" \
  PORTEMON_CONTAINER_RUNTIME="$RUNTIME" \
  PORTEMON_MODE=production \
  PORTEMON_DATA_DIR="$DATA_DIR" \
  "$SCRIPT_ROOT/scripts/restore.sh" \
  --snapshot "$RESTORED_SNAP_DIR" --confirm-service-id "$SERVICE_ID"
serve_container
curl -fsS "http://127.0.0.1:18080/v1/info" >"$TMP_DIR/info-after-restore.json"
python3 - "$TMP_DIR/info-after-restore.json" "$SERVICE_ID" "$EPOCH_BEFORE" <<'PY'
import json, sys
info = json.load(open(sys.argv[1]))
if info.get("service_id") != sys.argv[2]:
    print(f"error: service_id after restore = {info.get('service_id')!r}, want {sys.argv[2]!r}", file=sys.stderr)
    sys.exit(1)
if info.get("recovery_epoch") == sys.argv[3]:
    print("error: recovery_epoch unchanged after restore", file=sys.stderr)
    sys.exit(1)
PY
stop_container
printf 'restore restart OK (service_id preserved, epoch changed)\n'

# The strict path is unconditional: the privileged stat must
# find the database file with the image identity and private
# mode. A missing file or wrong owner/mode fails the smoke —
# it is never skipped because the runner cannot see into the
# 0700 directory.
if ! db_stat="$(stat_with_priv -c '%u:%g:%a' "$DATA_DIR/portemon.db" 2>/dev/null)"; then
  printf 'error: database file missing or unreadable under %s\n' "$DATA_DIR" >&2
  exit 1
fi
[ "$db_stat" = "$APP_UID:$APP_GID:600" ] || {
  printf 'error: database owner:mode = %q, want %q\n' "$db_stat" "$APP_UID:$APP_GID:600" >&2
  exit 1
}
printf 'database ownership %s OK\n' "$db_stat"

printf 'image smoke passed for %s\n' "$IMAGE"
