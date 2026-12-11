#!/usr/bin/env bash
set -euo pipefail

# Restore wrapper: delegate to the application's own restore
# command (binary via PORTEMON_SERVER_BIN, or a one-off container
# from PORTEMON_IMAGE sharing the data mount). It performs no
# database work itself and makes no host assumptions: the Go
# restore command takes the service and maintenance locks, so it
# refuses while the server is running — the deployment owner
# stops the service first, and the lock (not a host service
# manager) is the fencing proof.
#
# The snapshot input may live outside the data mount (the
# scheduler staging tree backup.sh writes): in image mode it is
# mounted read-only at /snapshot into the one-off restore
# container only. Coordinate with the backup scheduler before
# restoring: stop scheduled backup runs for the duration (the
# Go service/maintenance locks fence the server itself; the
# scheduler workflow lock is not taken here).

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

DATA_DIR="${PORTEMON_DATA_DIR:-/data}"
APP_MODE="${PORTEMON_MODE:-production}"
RESTORE_ARGS=(restore --snapshot "$SNAPSHOT_DIR" --confirm-service-id "$CONFIRM_SERVICE_ID")
if [ "$RESUME" -eq 1 ]; then
  RESTORE_ARGS+=(--resume)
fi

IMAGE="${PORTEMON_IMAGE:-}"
if [ -n "$IMAGE" ]; then
  RUNTIME="${PORTEMON_CONTAINER_RUNTIME:-docker}"
  command -v "$RUNTIME" >/dev/null 2>&1 || fail "container runtime not found: $RUNTIME"
  extra_mount=()
  case "$SNAPSHOT_DIR" in
  "$DATA_DIR"/*)
    container_snapshot="/data/${SNAPSHOT_DIR#"$DATA_DIR"/}"
    ;;
  *)
    container_snapshot="/snapshot"
    extra_mount=(-v "$SNAPSHOT_DIR:/snapshot:ro")
    ;;
  esac
  container_args=(restore --snapshot "$container_snapshot" --confirm-service-id "$CONFIRM_SERVICE_ID")
  if [ "$RESUME" -eq 1 ]; then
    container_args+=(--resume)
  fi
  # The image runs as its numeric identity (65532:65532); never
  # override it with the host caller's uid — restored files
  # would be owned by the wrong user and unreadable by the
  # service. The snapshot tree handed to the image must be
  # readable by that uid (the host-side restic restore arranges
  # traversal/read access before invoking this wrapper).
  exec "$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
    --cap-drop ALL --security-opt no-new-privileges --network none \
    -e "PORTEMON_MODE=$APP_MODE" \
    -e PORTEMON_DATA_DIR=/data \
    -v "$DATA_DIR:/data" \
    "${extra_mount[@]+"${extra_mount[@]}"}" \
    "$IMAGE" "${container_args[@]}"
fi

BINARY="${PORTEMON_SERVER_BIN:-}"
if [ -z "$BINARY" ]; then
  BINARY="$(command -v portemon-server || true)"
fi
[ -n "$BINARY" ] && [ -x "$BINARY" ] || fail "server binary not found (set PORTEMON_SERVER_BIN or PORTEMON_IMAGE)"

export PORTEMON_MODE="$APP_MODE"
export PORTEMON_DATA_DIR="$DATA_DIR"
exec "$BINARY" "${RESTORE_ARGS[@]}"
