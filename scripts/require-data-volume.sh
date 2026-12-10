#!/usr/bin/env bash
set -euo pipefail

# Verify that the production data directory is the expected mounted
# data volume. Reads the expected filesystem UUID, resolves the
# mountpoint through findmnt, and compares UUIDs. This script never
# mounts, formats, or repairs anything; a missing or wrong mount is a
# hard failure so the service can never fall back to an ordinary
# directory on the boot disk.
#
# The mountpoint and UUID file default to the production paths. The
# PORTEMON_DATA_VOLUME_MOUNT and PORTEMON_DATA_VOLUME_UUID_FILE
# environment variables override them for isolated testing only.

if [ "$#" -ne 0 ]; then
  printf 'usage: require-data-volume.sh (takes no arguments)\n' >&2
  exit 2
fi

mountpoint="${PORTEMON_DATA_VOLUME_MOUNT:-/var/lib/portemon}"
uuid_file="${PORTEMON_DATA_VOLUME_UUID_FILE:-/etc/portemon/data-volume.uuid}"

fail() {
  printf 'error: data volume check failed: %s\n' "$*" >&2
  exit 1
}

command -v findmnt >/dev/null 2>&1 || fail "findmnt is not available"

[ -f "$uuid_file" ] || fail "expected UUID file is missing: $uuid_file"

expected="$(cat "$uuid_file")" || fail "cannot read expected UUID file: $uuid_file"
case "$expected" in
*$'\n'*) fail "expected UUID file must contain exactly one UUID: $uuid_file" ;;
esac
[ -n "$expected" ] || fail "expected UUID file is empty: $uuid_file"
if ! [[ "$expected" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]; then
  fail "expected UUID file does not contain a valid UUID: $uuid_file"
fi

if ! actual="$(findmnt -n --mountpoint "$mountpoint" -o UUID 2>/dev/null)"; then
  fail "data directory is not a mountpoint: $mountpoint"
fi
actual="$(printf '%s' "$actual" | tr -d '[:space:]')"
[ -n "$actual" ] || fail "mounted filesystem at $mountpoint reports no UUID"

expected_lower="$(printf '%s' "$expected" | tr '[:upper:]' '[:lower:]')"
actual_lower="$(printf '%s' "$actual" | tr '[:upper:]' '[:lower:]')"
if [ "$expected_lower" != "$actual_lower" ]; then
  fail "filesystem UUID at $mountpoint does not match the expected data volume UUID"
fi

printf 'data volume at %s verified\n' "$mountpoint"
