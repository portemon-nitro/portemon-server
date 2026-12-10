#!/usr/bin/env bash
set -euo pipefail

# Production restore wrapper: verify the mounted data volume and that
# the service is stopped, then delegate to the Go restore command as
# the service user. It performs no database work itself.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

usage() {
  printf 'usage: restore.sh --snapshot DIR --confirm-service-id UUID [--resume]\n' >&2
}

SNAPSHOT_DIR=""
CONFIRM_SERVICE_ID=""
RESUME=0
declare -a RESTORE_ARGS=()

while [ "$#" -gt 0 ]; do
  case "$1" in
  --snapshot)
    [ "$#" -ge 2 ] || fail "--snapshot requires a value"
    SNAPSHOT_DIR="$2"
    shift 2
    ;;
  --confirm-service-id)
    [ "$#" -ge 2 ] || fail "--confirm-service-id requires a value"
    CONFIRM_SERVICE_ID="$2"
    shift 2
    ;;
  --resume)
    RESUME=1
    shift
    ;;
  *)
    usage
    exit 2
    ;;
  esac
done

[ -n "$SNAPSHOT_DIR" ] || {
  usage
  exit 2
}
[ -n "$CONFIRM_SERVICE_ID" ] || {
  usage
  exit 2
}
case "$SNAPSHOT_DIR" in
/*) ;;
*)
  printf 'error: --snapshot must be an absolute path\n' >&2
  exit 2
  ;;
esac
RESTORE_ARGS=(restore --snapshot "$SNAPSHOT_DIR" --confirm-service-id "$CONFIRM_SERVICE_ID")
if [ "$RESUME" -eq 1 ]; then
  RESTORE_ARGS+=(--resume)
fi

if [ -x "$SCRIPT_DIR/require-data-volume.sh" ]; then
  "$SCRIPT_DIR/require-data-volume.sh"
elif [ -x /usr/local/lib/portemon/require-data-volume.sh ]; then
  /usr/local/lib/portemon/require-data-volume.sh
else
  fail "data volume guard not found"
fi

command -v systemctl >/dev/null 2>&1 || fail "systemctl is required to verify the service is stopped"
service_state="$(systemctl is-active portemon.service 2>/dev/null || true)"
case "$service_state" in
active | activating | deactivating | reloading)
  fail "portemon.service is $service_state; stop it before restoring"
  ;;
esac

BINARY=/opt/portemon/current/portemon-server
[ -x "$BINARY" ] || fail "server binary not found: $BINARY"

export PORTEMON_MODE=production
export PORTEMON_DATA_DIR=/var/lib/portemon

if [ "$(id -u)" -eq 0 ]; then
  id portemon >/dev/null 2>&1 || fail "service user does not exist: portemon"
  runuser -u portemon -- test -r "$SNAPSHOT_DIR/portemon.db" ||
    fail "snapshot database is not readable by user portemon: $SNAPSHOT_DIR/portemon.db"
  runuser -u portemon -- test -r "$SNAPSHOT_DIR/manifest.json" ||
    fail "snapshot manifest is not readable by user portemon: $SNAPSHOT_DIR/manifest.json"
  exec runuser -u portemon -- env PORTEMON_MODE=production PORTEMON_DATA_DIR=/var/lib/portemon "$BINARY" "${RESTORE_ARGS[@]}"
elif [ "$(id -un)" = "portemon" ]; then
  exec "$BINARY" "${RESTORE_ARGS[@]}"
else
  fail "restore must run as root or as user portemon"
fi
