#!/usr/bin/env bash
set -euo pipefail

# Smoke-test a built portemon-server image end to end under the
# production ownership contract: the data directory is mode 0700
# owned by the image's numeric user (65532:65532), production
# mode init/serve on a read-only root filesystem, a non-root
# snapshot taken while serving, db-check of the snapshot, and a
# clean SIGTERM stop. Usage: image-smoke.sh IMAGE
#
# EXPECTED_VERSION / EXPECTED_COMMIT, when set, are asserted
# against /v1/info build identity.
#
# The runtime is ${CONTAINER_RUNTIME:-docker}; podman works too.
# Provisioning the 0700 app-owned directory needs chown rights:
# root and passwordless sudo take the strict path (what CI
# exercises); rootless podman uses its :U volume ownership; a
# plain local docker user without chown falls back to a
# world-writable directory with a loud warning — that fallback
# cannot establish the production ownership contract.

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

APP_UID=65532
APP_GID=65532

printf '== image identity ==\n'
IMAGE_USER="$("$RUNTIME" image inspect -f '{{.Config.User}}' "$IMAGE")"
[ "$IMAGE_USER" = "$APP_UID:$APP_GID" ] || {
  printf 'error: image user = %q, want %q\n' "$IMAGE_USER" "$APP_UID:$APP_GID" >&2
  exit 1
}
printf 'image user %s OK\n' "$IMAGE_USER"

TMP_DIR="$(mktemp -d)"
DATA_DIR="$TMP_DIR/data"
mkdir -p "$DATA_DIR"
CONTAINER_NAME="portemon-smoke-$$"
SUDO=""
DATA_VOLUME="$DATA_DIR:/data"
STRICT=1
if [ "$(id -u)" -eq 0 ]; then
  chown "$APP_UID:$APP_GID" "$DATA_DIR"
elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  SUDO=sudo
  sudo chown "$APP_UID:$APP_GID" "$DATA_DIR"
elif [ "$(basename "$RUNTIME")" = "podman" ] &&
  [ "$("$RUNTIME" info --format '{{.Host.Security.Rootless}}' 2>/dev/null || true)" = "true" ]; then
  # Rootless podman maps the container uid into the caller's
  # subuid range; :U hands the volume to the container user.
  DATA_VOLUME="$DATA_DIR:/data:U"
else
  STRICT=0
  printf 'warning: no chown available; falling back to a world-writable data directory (local-only, does not prove the production ownership contract)\n' >&2
fi
if [ "$STRICT" -eq 1 ]; then
  chmod 0700 "$DATA_DIR"
else
  chmod 0777 "$DATA_DIR"
fi
stat_with_priv() {
  if [ -n "$SUDO" ]; then
    sudo stat "$@"
  else
    stat "$@"
  fi
}
if [ "$STRICT" -eq 1 ] && { [ "$(id -u)" -eq 0 ] || [ -n "$SUDO" ]; }; then
  owner_mode="$(stat_with_priv -c '%u:%g:%a' "$DATA_DIR")"
  [ "$owner_mode" = "$APP_UID:$APP_GID:700" ] || {
    printf 'error: data directory owner:mode = %q, want %q\n' "$owner_mode" "$APP_UID:$APP_GID:700" >&2
    exit 1
  }
fi

cleanup() {
  "$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  if [ -n "$SUDO" ]; then
    "$SUDO" rm -rf "$TMP_DIR" >/dev/null 2>&1 || true
  fi
  rm -rf "$TMP_DIR" 2>/dev/null || {
    if [ "$(basename "$RUNTIME")" = "podman" ]; then
      "$RUNTIME" unshare rm -rf "$TMP_DIR" >/dev/null 2>&1 || true
    fi
  }
}
trap cleanup EXIT

run_once() {
  "$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
    --cap-drop ALL --security-opt no-new-privileges --network none \
    -e PORTEMON_MODE=production \
    -v "$DATA_VOLUME" \
    "$IMAGE" "$@"
}

printf '== version ==\n'
run_once version
printf '== init (production mode, mode-0700 app-owned directory) ==\n'
run_once init

printf '== serve (production mode, read-only root, non-root user) ==\n'
"$RUNTIME" run -d --name "$CONTAINER_NAME" --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges \
  -e PORTEMON_MODE=production \
  -e PORTEMON_LISTEN=0.0.0.0:8080 \
  -p 127.0.0.1:18080:8080 \
  -v "$DATA_VOLUME" \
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

printf '== clean SIGTERM shutdown ==\n'
"$RUNTIME" stop -t 10 "$CONTAINER_NAME" >/dev/null
exit_code="$("$RUNTIME" inspect -f '{{.State.ExitCode}}' "$CONTAINER_NAME")"
[ "$exit_code" = "0" ] || {
  printf 'error: container exit code after SIGTERM = %s, want 0\n' "$exit_code" >&2
  exit 1
}
"$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null

printf '== db-check via one-off command ==\n'
"$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges --network none \
  -e PORTEMON_MODE=production \
  -v "$DATA_DIR/smoke-snapshot:/data" \
  "$IMAGE" db-check

printf '== migrate (no-op on current schema) ==\n'
run_once migrate

# Restore the while-serving snapshot onto the same mount (the
# image identity owns every file), then serve again: the
# service identity survives, the recovery epoch changes.
SERVICE_ID="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["service_id"])' "$TMP_DIR/info.json")"
EPOCH_BEFORE="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["recovery_epoch"])' "$TMP_DIR/info.json")"
printf '== restore snapshot and restart ==\n'
run_once restore --snapshot /data/smoke-snapshot --confirm-service-id "$SERVICE_ID"
"$RUNTIME" run -d --name "$CONTAINER_NAME" --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges \
  -e PORTEMON_MODE=production \
  -e PORTEMON_LISTEN=0.0.0.0:8080 \
  -p 127.0.0.1:18080:8080 \
  -v "$DATA_VOLUME" \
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
  printf 'error: server did not become ready after restore\n' >&2
  "$RUNTIME" logs "$CONTAINER_NAME" >&2 || true
  exit 1
}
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
"$RUNTIME" stop -t 10 "$CONTAINER_NAME" >/dev/null
exit_code="$("$RUNTIME" inspect -f '{{.State.ExitCode}}' "$CONTAINER_NAME")"
[ "$exit_code" = "0" ] || {
  printf 'error: container exit code after restore restart = %s, want 0\n' "$exit_code" >&2
  exit 1
}
"$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null
printf 'restore restart OK (service_id preserved, epoch changed)\n'

if [ "$STRICT" -eq 1 ] && { [ "$(id -u)" -eq 0 ] || [ -n "$SUDO" ]; } && [ -f "$DATA_DIR/portemon.db" ]; then
  db_owner="$(stat_with_priv -c '%u:%g' "$DATA_DIR/portemon.db" 2>/dev/null || true)"
  if [ -n "$db_owner" ]; then
    [ "$db_owner" = "$APP_UID:$APP_GID" ] || {
      printf 'error: database owner = %q, want %q\n' "$db_owner" "$APP_UID:$APP_GID" >&2
      exit 1
    }
  fi
fi

printf 'image smoke passed for %s\n' "$IMAGE"
