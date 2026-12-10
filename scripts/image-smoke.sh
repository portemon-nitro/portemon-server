#!/usr/bin/env bash
set -euo pipefail

# Smoke-test a built portemon-server image end to end: explicit
# init, serve with a read-only root filesystem as the image's
# non-root user, readiness and info over a published loopback
# port, a one-off snapshot verified by db-check, version output,
# and a clean SIGTERM stop. Usage: image-smoke.sh IMAGE
#
# The runtime is ${CONTAINER_RUNTIME:-docker}; podman works too
# (rootless volume ownership differs, see the chmod note below).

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

TMP_DIR="$(mktemp -d)"
DATA_DIR="$TMP_DIR/data"
mkdir -p "$DATA_DIR"
# The image runs as uid/gid 65534 (distroless nonroot). A rootful
# runtime needs the bind-mounted data directory writable by that
# user; rootless runtimes map it to the invoking user instead.
chmod 0777 "$DATA_DIR"
CONTAINER_NAME="portemon-smoke-$$"
cleanup() {
  "$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

run_once() {
  "$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
    --cap-drop ALL --security-opt no-new-privileges \
    -e PORTEMON_MODE=development \
    -v "$DATA_DIR:/data" \
    "$IMAGE" "$@"
}

printf '== version ==\n'
run_once version
printf '== init ==\n'
run_once init

printf '== serve (read-only root, non-root user) ==\n'
"$RUNTIME" run -d --name "$CONTAINER_NAME" --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges \
  -e PORTEMON_MODE=development \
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
curl -fsS "http://127.0.0.1:18080/v1/info" >/dev/null
printf 'readyz and info OK\n'

printf '== clean SIGTERM shutdown ==\n'
"$RUNTIME" stop -t 10 "$CONTAINER_NAME" >/dev/null
exit_code="$("$RUNTIME" inspect -f '{{.State.ExitCode}}' "$CONTAINER_NAME")"
[ "$exit_code" = "0" ] || {
  printf 'error: container exit code after SIGTERM = %s, want 0\n' "$exit_code" >&2
  exit 1
}
"$RUNTIME" rm -f "$CONTAINER_NAME" >/dev/null

printf '== snapshot and db-check via one-off commands ==\n'
run_once snapshot --output /data/smoke-snapshot
"$RUNTIME" run --rm --read-only --tmpfs /tmp:size=64m \
  --cap-drop ALL --security-opt no-new-privileges \
  -e PORTEMON_MODE=development \
  -v "$DATA_DIR/smoke-snapshot:/data" \
  "$IMAGE" db-check

printf 'image smoke passed for %s\n' "$IMAGE"
