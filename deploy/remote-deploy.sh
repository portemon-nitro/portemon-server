#!/usr/bin/env bash
set -euo pipefail

# Host-side deployment script. Transferred by scripts/deploy.sh to
# ~/.portemon-deploy/remote-deploy.sh and executed once via sudo;
# every step here runs as root on the host. It installs one verified
# release, runs the binary's own snapshot/migration/check commands as
# the service user, publishes configuration, updates only the owned
# host firewall rules, and starts the service. Database work is
# delegated entirely to the portemon-server binary.

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

[ "$#" -eq 8 ] || fail "usage: remote-deploy.sh COMMIT VERSION GOARCH PUBLIC_ENABLED HOSTNAME ARCHIVE_SHA256 SCRIPT_SHA256 STAGING_DIR"
commit="$1"
version="$2"
goarch="$3"
public_enabled="$4"
hostname="$5"
archive_sha256="$6"
script_sha256="$7"
staging="$8"

case "$commit" in
*[!0-9a-f]*) fail "invalid commit" ;;
esac
[ "${#commit}" -eq 40 ] || fail "invalid commit"
case "$goarch" in
amd64 | arm64) ;;
*) fail "invalid architecture" ;;
esac
case "$public_enabled" in
true | false) ;;
*) fail "invalid public activation flag" ;;
esac
if [ "$public_enabled" = "true" ]; then
  [ -n "$hostname" ] || fail "public activation requires a hostname"
  public_url="https://$hostname"
else
  public_url=""
fi
case "$archive_sha256" in
*[!0-9a-f]*) fail "invalid archive checksum" ;;
esac
[ "${#archive_sha256}" -le 64 ] || fail "invalid archive checksum"

if [ -n "$script_sha256" ]; then
  actual_script_sha="$(sha256sum "$0" | cut -d ' ' -f 1)"
  [ "$actual_script_sha" = "$script_sha256" ] || fail "remote deploy script checksum does not match the transferred script"
fi

[ -d "$staging" ] || fail "staging directory is missing: $staging"

exec 9>/run/portemon-deploy.lock
flock -n 9 || fail "another deployment is in progress"

ARCHIVE="$staging/release.tar.gz"
[ -f "$ARCHIVE" ] || fail "release archive is missing from the staging directory"

# Install the mount guard and service unit from the reviewed transfer
# before anything else, so the host always runs the checked-in unit.
install -m 0755 "$staging/require-data-volume.sh" /usr/local/lib/portemon/require-data-volume.sh
install -m 0644 "$staging/portemon.service" /etc/systemd/system/portemon.service
systemctl daemon-reload
/usr/local/lib/portemon/require-data-volume.sh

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

release_dir="/opt/portemon/releases/$commit"
if [ -e "$release_dir/portemon-server" ]; then
  existing_sha="$(sha256sum "$release_dir/portemon-server" | cut -d ' ' -f 1)"
  [ "$existing_sha" = "$actual_binary_sha" ] || fail "release directory $release_dir already exists with different contents"
else
  incoming="/opt/portemon/releases/.incoming.$commit.$$"
  mkdir -p "$incoming"
  cp "$binary" "$incoming/portemon-server"
  cp "$manifest" "$incoming/manifest.json"
  chmod 0755 "$incoming/portemon-server"
  chmod 0644 "$incoming/manifest.json"
  chown -R root:root "$incoming"
  mv "$incoming" "$release_dir"
  chmod 0555 "$release_dir"
fi

staged_env="$staging/server.env"
staged_caddyfile="$staging/Caddyfile"
[ -f "$staged_env" ] || fail "rendered server environment is missing from the staging directory"
[ -f "$staged_caddyfile" ] || fail "rendered Caddy configuration is missing from the staging directory"

if [ "$public_enabled" = "true" ]; then
  command -v caddy >/dev/null 2>&1 || fail "caddy is required for public activation but is not installed"
fi
if command -v caddy >/dev/null 2>&1; then
  env HOME=/root XDG_DATA_HOME=/var/lib/caddy XDG_CONFIG_HOME=/etc/caddy \
    caddy validate --config "$staged_caddyfile" --adapter caddyfile >/dev/null ||
    fail "staged Caddy configuration is invalid; the previous configuration is untouched"
fi

run_portemon() {
  runuser -u portemon -- env \
    PORTEMON_MODE=production \
    PORTEMON_DATA_DIR=/var/lib/portemon \
    PORTEMON_LISTEN=127.0.0.1:8080 \
    PORTEMON_PUBLIC_URL="$public_url" \
    PORTEMON_LOG_LEVEL=info \
    "$@"
}

new_binary="$release_dir/portemon-server"

# Validate configuration and database reachability before stopping
# the running service. A missing database fails here, explicitly;
# deployment never initializes one.
run_portemon "$new_binary" db-check ||
  fail "database check failed before deployment; if the database is uninitialized, run the explicit init step first (see the deployment runbook)"

timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
config_backup="/opt/portemon/config-backups/$timestamp-$commit"
mkdir -p "$config_backup"
if [ -f /etc/portemon/server.env ]; then
  cp -a /etc/portemon/server.env "$config_backup/server.env"
fi
if [ -f /etc/caddy/Caddyfile ]; then
  cp -a /etc/caddy/Caddyfile "$config_backup/Caddyfile"
fi
previous_release=""
if [ -L /opt/portemon/current ]; then
  previous_release="$(readlink /opt/portemon/current)"
  printf '%s\n' "$previous_release" >"$config_backup/previous-current"
fi

restore_previous_config() {
  if [ -f "$config_backup/server.env" ]; then
    install -m 0644 "$config_backup/server.env" /etc/portemon/server.env
  fi
  if [ -f "$config_backup/Caddyfile" ]; then
    mkdir -p /etc/caddy
    install -m 0644 "$config_backup/Caddyfile" /etc/caddy/Caddyfile
  fi
}

systemctl stop portemon

snapshot_dir="/var/lib/portemon/pre-deploy/$timestamp-$commit"
mkdir -p "$(dirname "$snapshot_dir")"
chown portemon:portemon "$(dirname "$snapshot_dir")"
if ! run_portemon "$new_binary" snapshot --output "$snapshot_dir"; then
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

mkdir -p /etc/portemon /etc/caddy
publish_file "$staged_env" /etc/portemon/server.env
publish_file "$staged_caddyfile" /etc/caddy/Caddyfile

ln -s "$release_dir" "/opt/portemon/.current.tmp.$$"
mv -T "/opt/portemon/.current.tmp.$$" /opt/portemon/current

firewall_rule() {
  local action="$1"
  local port="$2"
  local comment="$3"
  case "$action" in
  add)
    if ! iptables -C INPUT -p tcp --dport "$port" -m comment --comment "$comment" -j ACCEPT 2>/dev/null; then
      iptables -I INPUT 1 -p tcp --dport "$port" -m comment --comment "$comment" -j ACCEPT
    fi
    ;;
  remove)
    while iptables -C INPUT -p tcp --dport "$port" -m comment --comment "$comment" -j ACCEPT 2>/dev/null; do
      iptables -D INPUT -p tcp --dport "$port" -m comment --comment "$comment" -j ACCEPT
    done
    ;;
  esac
}

if [ "$public_enabled" = "true" ]; then
  command -v iptables >/dev/null 2>&1 || {
    restore_previous_config
    fail "iptables is required for public activation; previous configuration restored, service left stopped"
  }
  firewall_rule add 80 portemon-public-80 || {
    restore_previous_config
    fail "failed to add the owned public HTTP firewall rule; previous configuration restored, service left stopped"
  }
  firewall_rule add 443 portemon-public-443 || {
    restore_previous_config
    fail "failed to add the owned public HTTPS firewall rule; previous configuration restored, service left stopped"
  }
else
  if command -v iptables >/dev/null 2>&1; then
    firewall_rule remove 80 portemon-public-80
    firewall_rule remove 443 portemon-public-443
  fi
fi
if command -v netfilter-persistent >/dev/null 2>&1; then
  netfilter-persistent save || fail "failed to persist host firewall rules"
fi

if [ "$public_enabled" = "true" ]; then
  systemctl enable caddy >/dev/null
  if ! systemctl reload caddy 2>/dev/null; then
    systemctl restart caddy
  fi
  systemctl is-active --quiet caddy || {
    restore_previous_config
    fail "caddy failed to start with the new configuration; previous configuration restored, service left stopped"
  }
else
  if systemctl cat caddy >/dev/null 2>&1; then
    if ! systemctl disable --now caddy >/dev/null; then
      printf 'warning: failed to stop/disable caddy in non-public mode
' >&2
    fi
  fi
fi

systemctl start portemon

ready=0
for _ in $(seq 1 40); do
  if curl -fsS --max-time 2 http://127.0.0.1:8080/readyz >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ "$ready" -ne 1 ]; then
  if ! systemctl stop portemon; then
    printf 'warning: failed to stop portemon after readiness failure
' >&2
  fi
  restore_previous_config
  fail "service did not become ready after activation; previous configuration restored and service left stopped. Check: journalctl -u portemon. Snapshot retained at $snapshot_dir; previous release: ${previous_release:-none recorded in $config_backup}"
fi

printf 'deployed commit %s (version %s)\n' "$commit" "$version"
printf 'pre-deployment snapshot: %s\n' "$snapshot_dir"
printf 'previous configuration backup: %s\n' "$config_backup"
