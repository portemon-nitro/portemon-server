#!/usr/bin/env bash
set -euo pipefail

# Deploy one verified release artifact to a host over SSH. All local
# validation (manifest, archive members, checksums, runtime
# configuration) completes before any remote contact. The remote
# stage transfers the artifact plus rendered configuration to a
# staging directory and runs the transferred remote deploy script
# once via sudo; that script owns the host-side sequence and
# delegates all database work to the portemon-server binary.
#
# Usage:
#   deploy.sh --host operator@host --artifact FILE --manifest FILE \
#     --runtime-config FILE --known-hosts FILE

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

host=""
artifact=""
manifest_file=""
runtime_config=""
known_hosts=""
while [ "$#" -gt 0 ]; do
  case "$1" in
  --host)
    [ "$#" -ge 2 ] || fail "usage: deploy.sh --host HOST --artifact FILE --manifest FILE --runtime-config FILE --known-hosts FILE"
    host="$2"
    shift 2
    ;;
  --artifact)
    [ "$#" -ge 2 ] || fail "usage: deploy.sh --host HOST --artifact FILE --manifest FILE --runtime-config FILE --known-hosts FILE"
    artifact="$2"
    shift 2
    ;;
  --manifest)
    [ "$#" -ge 2 ] || fail "usage: deploy.sh --host HOST --artifact FILE --manifest FILE --runtime-config FILE --known-hosts FILE"
    manifest_file="$2"
    shift 2
    ;;
  --runtime-config)
    [ "$#" -ge 2 ] || fail "usage: deploy.sh --host HOST --artifact FILE --manifest FILE --runtime-config FILE --known-hosts FILE"
    runtime_config="$2"
    shift 2
    ;;
  --known-hosts)
    [ "$#" -ge 2 ] || fail "usage: deploy.sh --host HOST --artifact FILE --manifest FILE --runtime-config FILE --known-hosts FILE"
    known_hosts="$2"
    shift 2
    ;;
  *)
    fail "unknown argument: $1"
    ;;
  esac
done

[ -n "$host" ] || fail "--host is required"
[ -n "$artifact" ] || fail "--artifact is required"
[ -n "$manifest_file" ] || fail "--manifest is required"
[ -n "$runtime_config" ] || fail "--runtime-config is required"
[ -n "$known_hosts" ] || fail "--known-hosts is required"

abs_path() {
  case "$1" in
  /*) printf '%s' "$1" ;;
  *) printf '%s/%s' "$PWD" "$1" ;;
  esac
}
artifact="$(abs_path "$artifact")"
manifest_file="$(abs_path "$manifest_file")"
runtime_config="$(abs_path "$runtime_config")"
known_hosts="$(abs_path "$known_hosts")"

command -v python3 >/dev/null 2>&1 || fail "python3 is required"
command -v tar >/dev/null 2>&1 || fail "tar is required"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required"

[ -f "$artifact" ] || fail "artifact not found: $artifact"
[ -f "$manifest_file" ] || fail "manifest not found: $manifest_file"
[ -f "$runtime_config" ] || fail "runtime configuration not found: $runtime_config"
[ -f "$known_hosts" ] || fail "known-hosts file not found: $known_hosts"
[ -s "$known_hosts" ] || fail "known-hosts file is empty: $known_hosts"

caddy_template="$ROOT/deploy/Caddyfile.tmpl"
remote_script="$ROOT/deploy/remote-deploy.sh"
service_unit="$ROOT/deploy/portemon.service"
guard_script="$ROOT/scripts/require-data-volume.sh"
[ -f "$caddy_template" ] || fail "Caddy template not found: $caddy_template"
[ -f "$remote_script" ] || fail "remote deploy script not found: $remote_script"
[ -f "$service_unit" ] || fail "service unit not found: $service_unit"
[ -f "$guard_script" ] || fail "mount guard not found: $guard_script"

# --- Validate the release manifest (strict shape) -------------------
manifest_fields="$(python3 - "$manifest_file" <<'PY'
import json
import re
import sys


def no_duplicates(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate key: {key}")
        result[key] = value
    return result


def require(condition, message):
    if not condition:
        raise ValueError(message)


with open(sys.argv[1], encoding="utf-8") as handle:
    data = json.load(handle, object_pairs_hook=no_duplicates)

require(isinstance(data, dict), "manifest must be a JSON object")
expected_keys = {
    "format",
    "commit",
    "version",
    "go_version",
    "goos",
    "goarch",
    "binary_sha256",
}
require(set(data) == expected_keys, "manifest keys must be exactly the portemon-release-v1 fields")
for key in expected_keys:
    require(isinstance(data[key], str), f"manifest field {key} must be a string")
require(data["format"] == "portemon-release-v1", "unknown manifest format")
require(re.fullmatch(r"[0-9a-f]{40}", data["commit"]) is not None, "manifest commit must be a full SHA-1")
require(
    re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+\-]*", data["version"]) is not None,
    "manifest version is malformed",
)
require(re.fullmatch(r"go[0-9][0-9A-Za-z.]*", data["go_version"]) is not None, "manifest go_version is malformed")
require(data["goos"] == "linux", "manifest goos must be linux")
require(data["goarch"] in {"amd64", "arm64"}, "manifest goarch must be amd64 or arm64")
require(re.fullmatch(r"[0-9a-f]{64}", data["binary_sha256"]) is not None, "manifest binary_sha256 is malformed")
print("\t".join([data["commit"], data["version"], data["go_version"], data["goarch"], data["binary_sha256"]]))
PY
)" || fail "release manifest validation failed: $manifest_file"
IFS=$'\t' read -r commit version _go_version goarch binary_sha256 <<EOF
$manifest_fields
EOF

# --- Validate the typed runtime configuration -----------------------
runtime_fields="$(python3 - "$runtime_config" <<'PY'
import json
import re
import sys


def no_duplicates(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate key: {key}")
        result[key] = value
    return result


def require(condition, message):
    if not condition:
        raise ValueError(message)


def valid_hostname(name):
    if not name or len(name) > 253 or name != name.lower():
        return False
    if re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+", name):
        return False
    labels = name.split(".")
    if len(labels) < 2:
        return False
    for label in labels:
        if re.fullmatch(r"[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?", label) is None:
            return False
    if not any(char.isalpha() for char in labels[-1]):
        return False
    return True


with open(sys.argv[1], encoding="utf-8") as handle:
    data = json.load(handle, object_pairs_hook=no_duplicates)

require(isinstance(data, dict), "runtime configuration must be a JSON object")
require(
    set(data) == {"format", "public_enabled", "public_hostname"},
    "runtime configuration keys must be exactly the portemon-runtime-v1 fields",
)
require(data["format"] == "portemon-runtime-v1", "unknown runtime configuration format")
require(isinstance(data["public_enabled"], bool), "public_enabled must be a boolean")
hostname = data["public_hostname"]
if data["public_enabled"]:
    require(isinstance(hostname, str), "public activation requires a hostname")
    require(valid_hostname(hostname), "public hostname is not a valid lowercase DNS hostname")
    print(f"true\t{hostname}")
else:
    require(hostname is None, "public_hostname must be null while public activation is off")
    print("false\t")
PY
)" || fail "runtime configuration validation failed: $runtime_config"
IFS=$'\t' read -r public_enabled public_hostname <<EOF
$runtime_fields
EOF

# --- Validate the archive before any remote contact -----------------
members="$(tar -tzf "$artifact" 2>/dev/null)" || fail "artifact is not a readable gzip tar archive: $artifact"
binary_count=0
manifest_count=0
while IFS= read -r member; do
  case "$member" in
  /*)
    fail "archive member is absolute: $member"
    ;;
  ../* | */../* | */.. | ..)
    fail "archive member traverses directories: $member"
    ;;
  portemon-server)
    binary_count=$((binary_count + 1))
    ;;
  manifest.json)
    manifest_count=$((manifest_count + 1))
    ;;
  *)
    fail "unexpected archive member: $member"
    ;;
  esac
done <<EOF
$members
EOF
[ "$binary_count" -eq 1 ] || fail "archive must contain exactly one portemon-server member"
[ "$manifest_count" -eq 1 ] || fail "archive must contain exactly one manifest.json member"

work_dir="$(mktemp -d)"
cleanup_work() {
  rm -rf "$work_dir"
}
trap cleanup_work EXIT

tar -xzf "$artifact" -C "$work_dir" portemon-server manifest.json
extracted_binary="$work_dir/portemon-server"
extracted_manifest="$work_dir/manifest.json"
[ -x "$extracted_binary" ] || fail "archived binary is not executable"
actual_binary_sha="$(sha256sum "$extracted_binary" | cut -d ' ' -f 1)"
[ "$actual_binary_sha" = "$binary_sha256" ] || fail "binary checksum does not match the release manifest"

python3 - "$manifest_file" "$extracted_manifest" <<'PY' || fail "archived manifest does not match the supplied manifest"
import json
import sys


def load(path):
    with open(path, encoding="utf-8") as handle:
        return json.load(handle)


if load(sys.argv[1]) != load(sys.argv[2]):
    raise SystemExit(1)
PY

archive_sha256="$(sha256sum "$artifact" | cut -d ' ' -f 1)"

# --- Render non-secret host configuration ---------------------------
transfer_dir="$work_dir/transfer"
mkdir -p "$transfer_dir"
cp "$artifact" "$transfer_dir/release.tar.gz"

public_url=""
if [ "$public_enabled" = "true" ]; then
  public_url="https://$public_hostname"
  sed "s/__HOSTNAME__/$public_hostname/" "$caddy_template" >"$transfer_dir/Caddyfile"
else
  printf '{\n\tadmin 127.0.0.1:2019\n}\n' >"$transfer_dir/Caddyfile"
fi

cat >"$transfer_dir/server.env" <<EOF
PORTEMON_MODE=production
PORTEMON_LISTEN=127.0.0.1:8080
PORTEMON_DATA_DIR=/var/lib/portemon
PORTEMON_PUBLIC_URL=$public_url
PORTEMON_LOG_LEVEL=info
EOF

cp "$remote_script" "$transfer_dir/remote-deploy.sh"
cp "$guard_script" "$transfer_dir/require-data-volume.sh"
cp "$service_unit" "$transfer_dir/portemon.service"

if command -v caddy >/dev/null 2>&1; then
  caddy validate --config "$transfer_dir/Caddyfile" --adapter caddyfile >/dev/null 2>&1 ||
    fail "rendered Caddy configuration is invalid"
fi

script_sha256="$(sha256sum "$remote_script" | cut -d ' ' -f 1)"

# --- Remote stage: reached only after every local check passed ------
ssh_options=(
  -o BatchMode=yes
  -o StrictHostKeyChecking=yes
  -o UserKnownHostsFile="$known_hosts"
  -o GlobalKnownHostsFile=/dev/null
  -o ConnectTimeout=15
)

case "$goarch" in
amd64) expected_machine="x86_64" ;;
arm64) expected_machine="aarch64" ;;
esac

printf 'local validation passed; contacting %s\n' "$host"
ssh "${ssh_options[@]}" -- "$host" \
  "test \"\$(uname -m)\" = '$expected_machine' && /usr/local/lib/portemon/require-data-volume.sh && command -v python3 systemctl tar sha256sum curl runuser >/dev/null && mkdir -p ~/.portemon-deploy"

remote_staging=""
cleanup_remote() {
  if [ -n "$remote_staging" ]; then
    if ! ssh "${ssh_options[@]}" -- "$host" "rm -rf '$remote_staging'" >/dev/null 2>&1; then
      printf 'warning: could not clean remote staging directory %s\n' "$remote_staging" >&2
    fi
  fi
}
trap 'cleanup_remote; cleanup_work' EXIT

remote_staging="$(ssh "${ssh_options[@]}" -- "$host" 'mktemp -d "$HOME/.portemon-deploy-staging.XXXXXX"')"
case "$remote_staging" in
*".portemon-deploy-staging."*) ;;
*) fail "unexpected remote staging path: $remote_staging" ;;
esac
case "$remote_staging" in
*" "*) fail "unexpected remote staging path: $remote_staging" ;;
esac

scp "${ssh_options[@]}" \
  "$transfer_dir/release.tar.gz" \
  "$transfer_dir/server.env" \
  "$transfer_dir/Caddyfile" \
  "$transfer_dir/require-data-volume.sh" \
  "$transfer_dir/portemon.service" \
  "$host:$remote_staging/"

scp "${ssh_options[@]}" "$transfer_dir/remote-deploy.sh" "$host:~/.portemon-deploy/remote-deploy.sh"

ssh "${ssh_options[@]}" -- "$host" \
  "sudo ~/.portemon-deploy/remote-deploy.sh '$commit' '$version' '$goarch' '$public_enabled' '$public_hostname' '$archive_sha256' '$script_sha256' '$remote_staging'"

printf 'deployed commit %s (version %s, %s) to %s\n' "$commit" "$version" "$goarch" "$host"
if [ "$public_enabled" = "true" ]; then
  printf 'public activation enabled for %s; verify DNS resolves and HTTPS responds:\n' "$public_hostname"
  printf '  curl -fsS https://%s/readyz\n' "$public_hostname"
fi
