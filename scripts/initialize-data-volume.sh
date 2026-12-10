#!/usr/bin/env bash
set -euo pipefail

# One-time setup of the persistent data volume: format the explicitly
# selected blank device only with --format-empty, mount its filesystem
# at the production data directory, record its UUID as the expected
# identity, and create the backup staging directory. Re-running
# against an existing filesystem mounts it without formatting.
# Ambiguous signatures and the boot device are hard failures. This
# script must run as root on the host; it is never invoked by deploy
# or by service startup.
#
# The configured device defaults to the paravirtualized attachment
# declared for the data volume. The mountpoint and UUID file default
# to the production paths; PORTEMON_DATA_VOLUME_DEVICE,
# PORTEMON_DATA_VOLUME_MOUNT, and PORTEMON_DATA_VOLUME_UUID_FILE
# override them for isolated testing only.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

device=""
format_empty=0
while [ "$#" -gt 0 ]; do
  case "$1" in
  --device)
    [ "$#" -ge 2 ] || {
      printf 'error: --device requires a path\n' >&2
      exit 2
    }
    device="$2"
    shift 2
    ;;
  --format-empty)
    format_empty=1
    shift
    ;;
  *)
    printf 'usage: initialize-data-volume.sh --device PATH [--format-empty]\n' >&2
    exit 2
    ;;
  esac
done

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

[ -n "$device" ] || fail "--device is required"
configured_device="${PORTEMON_DATA_VOLUME_DEVICE:-/dev/oracleoci/oraclevdb}"
[ "$device" = "$configured_device" ] || fail "device must be the configured data volume path: $configured_device"

mountpoint="${PORTEMON_DATA_VOLUME_MOUNT:-/var/lib/portemon}"
uuid_file="${PORTEMON_DATA_VOLUME_UUID_FILE:-/etc/portemon/data-volume.uuid}"
fstab_file="${PORTEMON_FSTAB_FILE:-/etc/fstab}"

[ "$EUID" -eq 0 ] || fail "must run as root"
command -v blkid >/dev/null 2>&1 || fail "blkid is not available"
command -v findmnt >/dev/null 2>&1 || fail "findmnt is not available"
[ -b "$device" ] || fail "device is not a block device: $device"
device="$(readlink -f "$device")"

# Serialize initialization attempts on the host.
lock_file="/run/portemon-initialize-data-volume.lock"
exec 9>"$lock_file"
flock -n 9 || fail "another data volume initialization is in progress"

# Refuse the boot device and any partition on the boot disk.
root_source="$(findmnt -n -o SOURCE /)" || fail "cannot determine the root filesystem device"
root_disk=""
if command -v lsblk >/dev/null 2>&1; then
  root_disk="$(lsblk -no PKNAME "$(readlink -f "$root_source")" 2>/dev/null | head -n 1 || true)"
fi
case "$(readlink -f "$root_source")" in
"$device") fail "device is the root filesystem" ;;
esac
if [ -n "$root_disk" ]; then
  case "$device" in
  "/dev/$root_disk"*) fail "device is on the boot disk" ;;
  esac
fi

# Inspect signatures. A partition table, or more than one filesystem
# type, is ambiguous and fails closed.
signatures="$(blkid -o value -s TYPE -s PTYPE "$device" 2>/dev/null || true)"
if grep -qx 'gpt\|dos\|sgi\|sun' <<<"$signatures"; then
  fail "device carries a partition table; refusing to use it as the data volume: $device"
fi
type_count="$(printf '%s\n' "$signatures" | grep -c . || true)"
fs_type=""
if [ "$type_count" -gt 1 ]; then
  fail "device carries ambiguous signatures; refusing to format or mount it: $device"
elif [ "$type_count" -eq 1 ]; then
  fs_type="$(printf '%s\n' "$signatures" | head -n 1)"
fi

if [ -z "$fs_type" ]; then
  [ "$format_empty" -eq 1 ] || fail "device has no filesystem; pass --format-empty to create one explicitly"
  mkfs.ext4 -F "$device"
  fs_type="ext4"
fi

uuid="$(blkid -s UUID -o value "$device")"
[ -n "$uuid" ] || fail "cannot read filesystem UUID of $device"

mkdir -p "$mountpoint"

# Idempotent fstab entry: drop any previous managed block, keep all
# other lines untouched.
managed_begin="# BEGIN portemon data volume (managed by initialize-data-volume.sh)"
managed_end="# END portemon data volume"
tmp_fstab="$(mktemp)"
trap 'rm -f "$tmp_fstab"' EXIT
awk -v begin="$managed_begin" -v end="$managed_end" '
  $0 == begin { skip = 1; next }
  $0 == end { skip = 0; next }
  !skip { print }
' "$fstab_file" >"$tmp_fstab"
{
  printf '%s\n' "$managed_begin"
  printf 'UUID=%s %s %s defaults,nofail 0 2\n' "$uuid" "$mountpoint" "$fs_type"
  printf '%s\n' "$managed_end"
} >>"$tmp_fstab"
install -m 0644 "$tmp_fstab" "$fstab_file"
rm -f "$tmp_fstab"
trap - EXIT

# Record the expected identity root-owned, exactly one UUID per line.
uuid_dir="$(dirname "$uuid_file")"
mkdir -p "$uuid_dir"
tmp_uuid="$(mktemp "$uuid_dir/.data-volume.uuid.XXXXXX")"
trap 'rm -f "$tmp_uuid"' EXIT
printf '%s\n' "$uuid" >"$tmp_uuid"
chmod 0644 "$tmp_uuid"
mv "$tmp_uuid" "$uuid_file"
trap - EXIT

# Mount through fstab when not already mounted from this filesystem.
current_uuid=""
if current_uuid="$(findmnt -n --mountpoint "$mountpoint" -o UUID 2>/dev/null)"; then
  current_uuid="$(printf '%s' "$current_uuid" | tr -d '[:space:]')"
  [ "$current_uuid" = "$uuid" ] || fail "a different filesystem is already mounted at $mountpoint"
else
  mount "$mountpoint"
fi

id portemon >/dev/null 2>&1 || fail "service user portemon does not exist; run host bootstrap first"
mkdir -p "$mountpoint/backup-staging"
chown portemon:portemon "$mountpoint" "$mountpoint/backup-staging"
chmod 0700 "$mountpoint"

# Prove the shared guard accepts the result before reporting success.
guard="$SCRIPT_DIR/require-data-volume.sh"
if [ ! -x "$guard" ]; then
  guard="/usr/local/lib/portemon/require-data-volume.sh"
fi
[ -x "$guard" ] || fail "require-data-volume.sh not found next to this script or in /usr/local/lib/portemon"
PORTEMON_DATA_VOLUME_MOUNT="$mountpoint" PORTEMON_DATA_VOLUME_UUID_FILE="$uuid_file" \
  "$guard"

printf 'data volume initialized at %s (filesystem type %s)\n' "$mountpoint" "$fs_type"
