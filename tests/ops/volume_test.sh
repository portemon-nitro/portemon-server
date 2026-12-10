#!/usr/bin/env bash
set -euo pipefail

# Behavior checks for the data-volume mount guard. The guard is driven as
# a black box against an isolated fixture: a temporary directory stands
# in for the data mount, a temporary file holds the expected filesystem
# UUID, and a stubbed findmnt on PATH answers the mount query. No root,
# real mount, block device, or network access is required, and the
# fixture directory must be left byte-for-byte untouched in every case.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
GUARD="$ROOT/scripts/require-data-volume.sh"

if [ ! -x "$GUARD" ]; then
  printf 'error: mount guard is missing or not executable: %s\n' "$GUARD" >&2
  exit 1
fi

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

MOUNT_DIR="$TMP_DIR/data-mount"
UUID_FILE="$TMP_DIR/data-volume.uuid"
FINDMNT_LOG="$TMP_DIR/findmnt.log"
mkdir -p "$MOUNT_DIR" "$TMP_DIR/bin"
printf 'sentinel-data\n' >"$MOUNT_DIR/sentinel.txt"
printf 'not-a-database\n' >"$MOUNT_DIR/portemon.db"

GOOD_UUID="123e4567-e89b-12d3-a456-426614174000"
OTHER_UUID="223e4567-e89b-12d3-a456-426614174001"

# Stub findmnt: answers the UUID column query from FAKE_FINDMNT_UUID and
# fails with FAKE_FINDMNT_EXIT when set, mimicking an absent mount.
cat >"$TMP_DIR/bin/findmnt" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'findmnt %s\n' "$*" >>"${FINDMNT_LOG:-/dev/null}"
if [ "${FAKE_FINDMNT_EXIT:-0}" != "0" ]; then
  exit "${FAKE_FINDMNT_EXIT:-0}"
fi
uuid="${FAKE_FINDMNT_UUID:-}"
output=""
previous=""
for arg in "$@"; do
  if [ "$previous" = "-o" ] || [ "$previous" = "--output" ]; then
    output="$arg"
  fi
  case "$arg" in
  --output=*)
    output="${arg#--output=}"
    ;;
  -o?*)
    output="${arg#-o}"
    ;;
  esac
  previous="$arg"
done
if [ -z "$output" ]; then
  printf '%s\n' "$uuid"
  exit 0
fi
result=""
rest="$output"
while [ -n "$rest" ]; do
  case "$rest" in
  *,*)
    column="${rest%%,*}"
    rest="${rest#*,}"
    ;;
  *)
    column="$rest"
    rest=""
    ;;
  esac
  case "$column" in
  *UUID*)
    value="$uuid"
    ;;
  *SOURCE*)
    value="fake-device"
    ;;
  *TARGET*)
    value="${FAKE_FINDMNT_TARGET:-/var/lib/portemon}"
    ;;
  *FSTYPE*)
    value="ext4"
    ;;
  *)
    value="fake"
    ;;
  esac
  if [ -z "$result" ]; then
    result="$value"
  else
    result="$result,$value"
  fi
done
printf '%s\n' "$result"
STUB
chmod +x "$TMP_DIR/bin/findmnt"

export PATH="$TMP_DIR/bin:$PATH"
export FINDMNT_LOG

point_fixtures() {
  export PORTEMON_DATA_VOLUME_MOUNT="$MOUNT_DIR"
  export PORTEMON_DATA_MOUNT="$MOUNT_DIR"
  export DATA_VOLUME_MOUNT="$MOUNT_DIR"
  export PORTEMON_DATA_DIR="$MOUNT_DIR"
  export PORTEMON_DATA_VOLUME_UUID_FILE="$UUID_FILE"
  export PORTEMON_EXPECTED_UUID_FILE="$UUID_FILE"
  export DATA_VOLUME_UUID_FILE="$UUID_FILE"
}
point_fixtures

mount_state() {
  (cd "$MOUNT_DIR" && find . -type f | LC_ALL=C sort && cat sentinel.txt portemon.db)
}
INITIAL_STATE="$(mount_state)"

assert_mount_untouched() {
  local label="$1"
  if [ "$(mount_state)" != "$INITIAL_STATE" ]; then
    fail "$label: mount fixture was modified"
  fi
  if [ -e "$MOUNT_DIR/portemon.db-wal" ] || [ -e "$MOUNT_DIR/portemon.db-shm" ]; then
    fail "$label: database side files appeared in the mount fixture"
  fi
}

run_guard() {
  local label="$1"
  local expected="$2"
  local status=0
  : >"$FINDMNT_LOG"
  if "$GUARD" >"$TMP_DIR/guard.out" 2>&1; then
    status=0
  else
    status=$?
  fi
  assert_mount_untouched "$label"
  if [ "$expected" = "ok" ]; then
    if [ "$status" -ne 0 ]; then
      printf '%s\n' "$(cat "$TMP_DIR/guard.out")" >&2
      fail "$label: expected guard success, got exit $status"
    fi
    if [ ! -s "$FINDMNT_LOG" ]; then
      fail "$label: guard did not consult findmnt"
    fi
  else
    if [ "$status" -eq 0 ]; then
      fail "$label: expected guard failure, got exit 0"
    fi
  fi
  printf 'ok: %s\n' "$label"
}

printf '%s\n' "$GOOD_UUID" >"$UUID_FILE"
export FAKE_FINDMNT_EXIT=0
export FAKE_FINDMNT_UUID="$GOOD_UUID"
run_guard "correct filesystem UUID is accepted" ok

export FAKE_FINDMNT_EXIT=1
export FAKE_FINDMNT_UUID=""
run_guard "absent mount is rejected" fail

export FAKE_FINDMNT_EXIT=0
export FAKE_FINDMNT_UUID=""
run_guard "plain directory without a mount is rejected" fail

export FAKE_FINDMNT_UUID="$OTHER_UUID"
run_guard "wrong filesystem UUID is rejected" fail

export FAKE_FINDMNT_UUID="$GOOD_UUID"
printf 'not-a-uuid\n' >"$UUID_FILE"
run_guard "malformed expected UUID is rejected" fail

printf '' >"$UUID_FILE"
run_guard "empty expected UUID file is rejected" fail

printf '%s\n%s\n' "$GOOD_UUID" "$GOOD_UUID" >"$UUID_FILE"
run_guard "multiple expected UUIDs are rejected" fail

SAVED_UUID_FILE="$UUID_FILE"
UUID_FILE="$TMP_DIR/missing.uuid"
point_fixtures
run_guard "missing expected UUID file is rejected" fail
UUID_FILE="$SAVED_UUID_FILE"
point_fixtures

printf '%s\n' "$GOOD_UUID" >"$UUID_FILE"
export FAKE_FINDMNT_EXIT=0
export FAKE_FINDMNT_UUID="$GOOD_UUID"
run_guard "correct filesystem UUID is still accepted after failures" ok

printf '\nall volume guard checks passed\n'
