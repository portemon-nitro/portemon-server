#!/usr/bin/env bash
set -euo pipefail

# Host-side application deployment. Transferred by scripts/deploy.sh
# and executed once via sudo; every step here runs as root on the
# host. This script is application-scoped only: it installs one
# verified Portemon release under /opt/portemon, preserves the
# operator's /etc/portemon/server.env, runs the binaries' own
# snapshot/migration/check commands as the service user, and
# restarts the portemon service. It never touches the host reverse
# proxy, firewall, DNS, other sites, or OS provisioning; those are
# owned by the infrastructure repository.
#
# Upgrade order (F11): the *installed* release checks the database
# and takes the pre-upgrade snapshot at the old schema, then the new
# binary migrates, then the new binary's strict check and readiness
# gate activation. A migration failure leaves the service stopped
# with the snapshot retained; the old binary is never restarted
# against a newer schema.
#
# Install roots default to production paths and can be overridden
# (PORTEMON_OPT_DIR, PORTEMON_ETC_DIR, PORTEMON_SYSTEMD_DIR,
# PORTEMON_DATA_DIR) for fixture testing on a disposable host.

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

[ "$#" -eq 6 ] || fail "usage: remote-deploy.sh COMMIT VERSION GOARCH ARCHIVE_SHA256 SCRIPT_SHA256 STAGING_DIR"
commit="$1"
version="$2"
goarch="$3"
archive_sha256="$4"
script_sha256="$5"
staging="$6"

case "$commit" in
*[!0-9a-f]*) fail "invalid commit" ;;
esac
[ "${#commit}" -eq 40 ] || fail "invalid commit"
case "$goarch" in
amd64 | arm64) ;;
*) fail "invalid architecture" ;;
esac
case "$archive_sha256" in
*[!0-9a-f]*) fail "invalid archive checksum" ;;
esac
[ "${#archive_sha256}" -le 64 ] || fail "invalid archive checksum"

if [ -n "$script_sha256" ]; then
  actual_script_sha="$(sha256sum "$0" | cut -d ' ' -f 1)"
  [ "$actual_script_sha" = "$script_sha256" ] || fail "remote deploy script checksum does not match the transferred script"
fi

[ -d "$staging" ] || fail "staging directory is missing: $staging"

OPT_DIR="${PORTEMON_OPT_DIR:-/opt/portemon}"
ETC_DIR="${PORTEMON_ETC_DIR:-/etc/portemon}"
SYSTEMD_DIR="${PORTEMON_SYSTEMD_DIR:-/etc/systemd/system}"
DATA_DIR="${PORTEMON_DATA_DIR:-/var/lib/portemon}"

mkdir -p "$OPT_DIR"
exec 9>"$OPT_DIR/.deploy.lock"
flock -n 9 || fail "another deployment is in progress"

ARCHIVE="$staging/release.tar.gz"
[ -f "$ARCHIVE" ] || fail "release archive is missing from the staging directory"

# Install the application service unit from the reviewed transfer.
install -m 0644 "$staging/portemon.service" "$SYSTEMD_DIR/portemon.service"
systemctl daemon-reload
mkdir -p "$DATA_DIR"
chown portemon:portemon "$DATA_DIR" 2>/dev/null || true

case "$goarch" in
amd64) expected_machine="x86_64" ;;
arm64) expected_machine="aarch64" ;;
esac
host_machine="$(uname -m)"
[ "$host_machine" = "$expected_machine" ] || fail "release architecture $goarch does not match host $host_machine"

actual_archive_sha="$(sha256sum "$ARCHIVE" | cut -d ' ' -f 1)"
[ "$actual_archive_sha" = "$archive_sha256" ] || fail "release archive checksum changed in transit"

extract_dir="$staging/extract"
mkdir -p "$extract_dir"
tar -xzf "$ARCHIVE" -C "$extract_dir" portemon-server manifest.json
binary="$extract_dir/portemon-server"
manifest="$extract_dir/manifest.json"
[ -x "$binary" ] || fail "extracted release binary is not executable"

manifest_field() {
  python3 -c '
import json
import sys

with open(sys.argv[1], encoding="utf-8") as handle:
    data = json.load(handle)
value = data.get(sys.argv[2])
if not isinstance(value, str):
    raise SystemExit("manifest field is missing")
print(value)
' "$manifest" "$1"
}

expected_binary_sha="$(manifest_field binary_sha256)"
actual_binary_sha="$(sha256sum "$binary" | cut -d ' ' -f 1)"
[ "$actual_binary_sha" = "$expected_binary_sha" ] || fail "release binary checksum does not match its manifest"
[ "$(manifest_field commit)" = "$commit" ] || fail "release manifest commit does not match the deployment"
[ "$(manifest_field version)" = "$version" ] || fail "release manifest version does not match the deployment"
[ "$(manifest_field goarch)" = "$goarch" ] || fail "release manifest architecture does not match the deployment"

identity="$("$binary" version)"
for expected_pair in "\"commit\":\"$commit\"" "\"version\":\"$version\""; do
  case "$identity" in
  *"$expected_pair"*) ;;
  *) fail "release binary identity mismatch: $identity" ;;
  esac
done

release_dir="$OPT_DIR/releases/$commit"
if [ -e "$release_dir/portemon-server" ]; then
  existing_sha="$(sha256sum "$release_dir/portemon-server" | cut -d ' ' -f 1)"
  [ "$existing_sha" = "$actual_binary_sha" ] || fail "release directory $release_dir already exists with different contents"
else
  incoming="$OPT_DIR/releases/.incoming.$commit.$$"
  mkdir -p "$incoming"
  cp "$binary" "$incoming/portemon-server"
  cp "$manifest" "$incoming/manifest.json"
  chmod 0755 "$incoming/portemon-server"
  chmod 0644 "$incoming/manifest.json"
  chown -R root:root "$incoming" 2>/dev/null || true
  mkdir -p "$OPT_DIR/releases"
  mv "$incoming" "$release_dir"
  chmod 0555 "$release_dir"
fi

staged_env="$staging/server.env"
[ -f "$staged_env" ] || fail "rendered server environment is missing from the staging directory"

run_portemon() {
  local bin="$1"
  shift
  if [ "$(id -u)" -eq 0 ]; then
    runuser -u portemon -- env \
      PORTEMON_MODE=production \
      PORTEMON_DATA_DIR="$DATA_DIR" \
      "$bin" "$@"
  else
    env PORTEMON_MODE=production PORTEMON_DATA_DIR="$DATA_DIR" "$bin" "$@"
  fi
}

new_binary="$release_dir/portemon-server"

# The installed release (if any) owns the pre-upgrade check and
# snapshot at the current schema; the new binary must not gate an
# older valid database behind its own current-schema check before
# migration has had the chance to run.
previous_release=""
snapshot_binary="$new_binary"
if [ -L "$OPT_DIR/current" ]; then
  previous_release="$(readlink "$OPT_DIR/current")"
  if [ -x "$OPT_DIR/current/portemon-server" ]; then
    snapshot_binary="$OPT_DIR/current/portemon-server"
  fi
fi

run_portemon "$snapshot_binary" db-check ||
  fail "database check with the installed release failed before deployment; if the database is uninitialized, run the explicit init step first (see the deployment runbook)"

timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
config_backup="$OPT_DIR/config-backups/$timestamp-$commit"
mkdir -p "$(dirname "$config_backup")"
mkdir -p "$config_backup"
if [ -f "$ETC_DIR/server.env" ]; then
  cp -a "$ETC_DIR/server.env" "$config_backup/server.env"
fi
if [ -n "$previous_release" ]; then
  printf '%s\n' "$previous_release" >"$config_backup/previous-current"
fi

systemctl stop portemon.service 2>/dev/null || true

snapshot_dir="$DATA_DIR/pre-deploy/$timestamp-$commit"
mkdir -p "$(dirname "$snapshot_dir")"
chown portemon:portemon "$(dirname "$snapshot_dir")" 2>/dev/null || true
if ! run_portemon "$snapshot_binary" snapshot --output "$snapshot_dir"; then
  fail "pre-deployment snapshot failed; service left stopped, previous release untouched, recovery point $snapshot_dir may be incomplete"
fi

if ! run_portemon "$new_binary" migrate; then
  fail "database migration failed; service left stopped and the previous binary was NOT restarted (it may not support the schema). Snapshot retained at $snapshot_dir. Previous release: ${previous_release:-none recorded in $config_backup}"
fi
run_portemon "$new_binary" db-check ||
  fail "database check failed after migration; service left stopped, snapshot retained at $snapshot_dir"

publish_file() {
  local source_file="$1"
  local destination_file="$2"
  local tmp_file
  tmp_file="$(dirname "$destination_file")/.$(basename "$destination_file").tmp.$$"
  install -m 0644 "$source_file" "$tmp_file"
  mv "$tmp_file" "$destination_file"
}

# Preserve operator configuration across releases: only a first
# install (no existing server.env) receives the staged environment.
mkdir -p "$ETC_DIR"
if [ ! -f "$ETC_DIR/server.env" ]; then
  publish_file "$staged_env" "$ETC_DIR/server.env"
fi

ln -s "$release_dir" "$OPT_DIR/.current.tmp.$$"
mv -T "$OPT_DIR/.current.tmp.$$" "$OPT_DIR/current"

systemctl start portemon.service

# Readiness probe targets the configured loopback listener from
# the preserved operator environment.
listen_value="$(sed -n 's/^PORTEMON_LISTEN=//p' "$ETC_DIR/server.env" | head -n 1)"
[ -n "$listen_value" ] || listen_value="127.0.0.1:8080"
ready=0
for _ in $(seq 1 40); do
  if curl -fsS --max-time 2 "http://$listen_value/readyz" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ "$ready" -ne 1 ]; then
  if ! systemctl stop portemon.service; then
    printf 'warning: failed to stop portemon after readiness failure\n' >&2
  fi
  fail "service did not become ready after activation; service left stopped. Check: journalctl -u portemon. Snapshot retained at $snapshot_dir; previous release: ${previous_release:-none recorded in $config_backup}"
fi

# Bounded local retention: keep the newest three pre-deploy
# snapshots and release directories (never the live release).
prune_newest() {
  local dir="$1" keep="$2"
  [ -d "$dir" ] || return 0
  local count=0
  local entry
  # Oldest first by modification time; directory names are not
  # chronological for release commits.
  local ordered
  ordered="$(find "$dir" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %p\n' 2>/dev/null | sort -n | cut -d' ' -f2-)"
  [ -n "$ordered" ] || return 0
  while IFS= read -r entry; do
    [ -n "$entry" ] || continue
    count=$((count + 1))
  done <<EOF
$ordered
EOF
  [ "$count" -gt "$keep" ] || return 0
  local remaining=$((count - keep))
  while IFS= read -r entry; do
    [ -n "$entry" ] || continue
    [ "$remaining" -gt 0 ] || break
    [ "$entry" = "$release_dir" ] && continue
    rm -rf "$entry"
    remaining=$((remaining - 1))
  done <<EOF
$ordered
EOF
}
prune_newest "$DATA_DIR/pre-deploy" 3
prune_newest "$OPT_DIR/releases" 3
prune_newest "$OPT_DIR/config-backups" 3

printf 'deployed commit %s (version %s)\n' "$commit" "$version"
printf 'pre-deployment snapshot: %s\n' "$snapshot_dir"
printf 'previous configuration backup: %s\n' "$config_backup"
