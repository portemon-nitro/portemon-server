#!/usr/bin/env bash
set -euo pipefail

# Failure-path checks for the deployment command. The deploy script is
# driven as a black box with synthetic release fixtures in a temporary
# directory. Stub ssh/scp/rsync commands on PATH record every remote
# invocation, so each case can prove whether local validation stopped
# the deploy before any remote contact. No network, cloud account,
# production host, or real credentials are required.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
DEPLOY="$ROOT/scripts/deploy.sh"

if [ ! -x "$DEPLOY" ]; then
  printf 'error: deploy script is missing or not executable: %s\n' "$DEPLOY" >&2
  exit 1
fi
command -v python3 >/dev/null 2>&1 || {
  printf 'error: python3 is required to build archive fixtures\n' >&2
  exit 1
}
command -v tar >/dev/null 2>&1 || {
  printf 'error: tar is required to build archive fixtures\n' >&2
  exit 1
}
command -v sha256sum >/dev/null 2>&1 || {
  printf 'error: sha256sum is required to build archive fixtures\n' >&2
  exit 1
}

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

TMP_DIR="$(mktemp -d)"
trap 'chmod -R u+w "$TMP_DIR" 2>/dev/null; rm -rf "$TMP_DIR"' EXIT

STUB_LOG="$TMP_DIR/remote.log"
export STUB_LOG

mkdir -p "$TMP_DIR/bin" "$TMP_DIR/fixtures"

cat >"$TMP_DIR/bin/ssh" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'ssh %s\n' "$*" >>"${STUB_LOG:-/dev/null}"
printf 'stub ssh: host key verification failed\n' >&2
exit "${STUB_SSH_EXIT:-255}"
STUB

cat >"$TMP_DIR/bin/scp" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'scp %s\n' "$*" >>"${STUB_LOG:-/dev/null}"
exit 0
STUB

cat >"$TMP_DIR/bin/rsync" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'rsync %s\n' "$*" >>"${STUB_LOG:-/dev/null}"
exit 0
STUB

cat >"$TMP_DIR/bin/sftp" <<'STUB'
#!/usr/bin/env bash
set -u
printf 'sftp %s\n' "$*" >>"${STUB_LOG:-/dev/null}"
exit 0
STUB

chmod +x "$TMP_DIR/bin/ssh" "$TMP_DIR/bin/scp" "$TMP_DIR/bin/rsync" "$TMP_DIR/bin/sftp"
export PATH="$TMP_DIR/bin:$PATH"
export STUB_SSH_EXIT=255

BINARY_FILE="$TMP_DIR/fixtures/portemon-server"
printf '#!/bin/sh\nprintf "synthetic release binary\\n"\n' >"$BINARY_FILE"
chmod +x "$BINARY_FILE"
BINARY_SHA256="$(sha256sum "$BINARY_FILE" | cut -d ' ' -f 1)"
GOOD_COMMIT="0123456789abcdef0123456789abcdef01234567"

write_manifest() {
  local path="$1"
  local format="$2"
  local commit="$3"
  local goarch="$4"
  local sha256="$5"
  cat >"$path" <<EOF
{
  "format": "$format",
  "commit": "$commit",
  "version": "0.1.0",
  "go_version": "go1.27.5",
  "goos": "linux",
  "goarch": "$goarch",
  "binary_sha256": "$sha256"
}
EOF
}

VALID_MANIFEST="$TMP_DIR/fixtures/manifest.json"
write_manifest "$VALID_MANIFEST" "portemon-release-v1" "$GOOD_COMMIT" "arm64" "$BINARY_SHA256"

make_archive() {
  local dest="$1"
  local stage="$TMP_DIR/archive-stage"
  rm -rf "$stage"
  mkdir -p "$stage"
  cp "$BINARY_FILE" "$stage/portemon-server"
  cp "$VALID_MANIFEST" "$stage/manifest.json"
  tar -czf "$dest" -C "$stage" portemon-server manifest.json
}

make_bad_archive() {
  local dest="$1"
  local arcname="$2"
  local stage="$TMP_DIR/bad-archive-stage"
  rm -rf "$stage"
  mkdir -p "$stage"
  cp "$BINARY_FILE" "$stage/portemon-server"
  cp "$VALID_MANIFEST" "$stage/manifest.json"
  python3 - "$dest" "$stage" "$arcname" <<'PY'
import io
import sys
import tarfile

dest, stage, arcname = sys.argv[1], sys.argv[2], sys.argv[3]
with tarfile.open(dest, "w:gz") as archive:
    archive.add(stage + "/portemon-server", arcname="portemon-server")
    archive.add(stage + "/manifest.json", arcname="manifest.json")
    payload = b"planted outside the release directory\n"
    info = tarfile.TarInfo(arcname)
    info.size = len(payload)
    archive.addfile(info, io.BytesIO(payload))
PY
}

VALID_ARCHIVE="$TMP_DIR/fixtures/release.tar.gz"
make_archive "$VALID_ARCHIVE"

VALID_RUNTIME="$TMP_DIR/fixtures/runtime-disabled.json"
cat >"$VALID_RUNTIME" <<'EOF'
{"format":"portemon-runtime-v1","public_enabled":false,"public_hostname":null}
EOF

ENABLED_RUNTIME="$TMP_DIR/fixtures/runtime-enabled.json"
cat >"$ENABLED_RUNTIME" <<'EOF'
{"format":"portemon-runtime-v1","public_enabled":true,"public_hostname":"service.example.com"}
EOF

KNOWN_HOSTS="$TMP_DIR/fixtures/known_hosts"
printf 'deploy@test.invalid ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINEN1gybaLJvaz7HVw72PSHZF68jr1qmEIn2Eimker8e\n' >"$KNOWN_HOSTS"

HOST="deploy@test.invalid"
ARTIFACT="$VALID_ARCHIVE"
MANIFEST="$VALID_MANIFEST"
RUNTIME_CONFIG="$VALID_RUNTIME"

reset_fixtures() {
  ARTIFACT="$VALID_ARCHIVE"
  MANIFEST="$VALID_MANIFEST"
  RUNTIME_CONFIG="$VALID_RUNTIME"
}

run_deploy_expect_failure() {
  local label="$1"
  local expect_remote="$2"
  local status=0
  : >"$STUB_LOG"
  if timeout 60 "$DEPLOY" \
    --host "$HOST" \
    --artifact "$ARTIFACT" \
    --manifest "$MANIFEST" \
    --runtime-config "$RUNTIME_CONFIG" \
    --known-hosts "$KNOWN_HOSTS" >"$TMP_DIR/deploy.out" 2>&1; then
    status=0
  else
    status=$?
  fi
  if [ "$status" -eq 0 ]; then
    fail "$label: expected deploy failure, got exit 0"
  fi
  if [ "$expect_remote" = "no" ]; then
    if [ -s "$STUB_LOG" ]; then
      printf '%s\n' "$(cat "$TMP_DIR/deploy.out")" >&2
      printf '%s\n' "$(cat "$STUB_LOG")" >&2
      fail "$label: remote commands ran before local validation passed"
    fi
  else
    if ! grep -q '^ssh ' "$STUB_LOG"; then
      printf '%s\n' "$(cat "$TMP_DIR/deploy.out")" >&2
      fail "$label: valid local fixtures never reached the remote stage"
    fi
  fi
  printf 'ok: %s\n' "$label"
}

reset_fixtures
ARTIFACT="$TMP_DIR/fixtures/missing.tar.gz"
run_deploy_expect_failure "missing artifact is rejected locally" no

reset_fixtures
MANIFEST="$TMP_DIR/fixtures/missing.json"
run_deploy_expect_failure "missing manifest is rejected locally" no

reset_fixtures
RUNTIME_CONFIG="$TMP_DIR/fixtures/missing-runtime.json"
run_deploy_expect_failure "missing runtime configuration is rejected locally" no

reset_fixtures
KNOWN_HOSTS="$TMP_DIR/fixtures/missing-known-hosts"
run_deploy_expect_failure "missing known-hosts file is rejected locally" no
KNOWN_HOSTS="$TMP_DIR/fixtures/known_hosts"

: >"$STUB_LOG"
if timeout 60 "$DEPLOY" \
  --artifact "$VALID_ARCHIVE" \
  --manifest "$VALID_MANIFEST" \
  --runtime-config "$VALID_RUNTIME" \
  --known-hosts "$KNOWN_HOSTS" >"$TMP_DIR/deploy.out" 2>&1; then
  fail "missing host argument: expected deploy failure, got exit 0"
fi
if [ -s "$STUB_LOG" ]; then
  fail "missing host argument: remote commands ran"
fi
printf 'ok: %s\n' "missing host argument is rejected locally"

reset_fixtures
printf '{ not json\n' >"$TMP_DIR/fixtures/broken-manifest.json"
MANIFEST="$TMP_DIR/fixtures/broken-manifest.json"
run_deploy_expect_failure "malformed manifest JSON is rejected locally" no

reset_fixtures
printf 'this is not an archive\n' >"$TMP_DIR/fixtures/not-an-archive.tar.gz"
ARTIFACT="$TMP_DIR/fixtures/not-an-archive.tar.gz"
run_deploy_expect_failure "non-archive artifact is rejected locally" no

reset_fixtures
write_manifest "$TMP_DIR/fixtures/wrong-format.json" "portemon-release-v999" "$GOOD_COMMIT" "arm64" "$BINARY_SHA256"
MANIFEST="$TMP_DIR/fixtures/wrong-format.json"
run_deploy_expect_failure "unknown manifest format is rejected locally" no

reset_fixtures
write_manifest "$TMP_DIR/fixtures/short-commit.json" "portemon-release-v1" "0123abcd" "arm64" "$BINARY_SHA256"
MANIFEST="$TMP_DIR/fixtures/short-commit.json"
run_deploy_expect_failure "short commit is rejected locally" no

reset_fixtures
write_manifest "$TMP_DIR/fixtures/bad-arch.json" "portemon-release-v1" "$GOOD_COMMIT" "riscv64" "$BINARY_SHA256"
MANIFEST="$TMP_DIR/fixtures/bad-arch.json"
run_deploy_expect_failure "unsupported architecture is rejected locally" no

reset_fixtures
write_manifest "$TMP_DIR/fixtures/wrong-sha.json" "portemon-release-v1" "$GOOD_COMMIT" "arm64" "0000000000000000000000000000000000000000000000000000000000000000"
MANIFEST="$TMP_DIR/fixtures/wrong-sha.json"
run_deploy_expect_failure "binary checksum mismatch is rejected locally" no

reset_fixtures
TRAVERSAL_ARCHIVE="$TMP_DIR/fixtures/traversal.tar.gz"
make_bad_archive "$TRAVERSAL_ARCHIVE" "../evil.txt"
ARTIFACT="$TRAVERSAL_ARCHIVE"
run_deploy_expect_failure "archive with traversing member is rejected locally" no

reset_fixtures
ABSOLUTE_ARCHIVE="$TMP_DIR/fixtures/absolute.tar.gz"
make_bad_archive "$ABSOLUTE_ARCHIVE" "/tmp/evil.txt"
ARTIFACT="$ABSOLUTE_ARCHIVE"
run_deploy_expect_failure "archive with absolute member is rejected locally" no

reset_fixtures
printf '{ broken\n' >"$TMP_DIR/fixtures/broken-runtime.json"
RUNTIME_CONFIG="$TMP_DIR/fixtures/broken-runtime.json"
run_deploy_expect_failure "malformed runtime configuration is rejected locally" no

reset_fixtures
printf '%s\n' '{"format":"portemon-runtime-v99","public_enabled":false,"public_hostname":null}' >"$TMP_DIR/fixtures/wrong-runtime-format.json"
RUNTIME_CONFIG="$TMP_DIR/fixtures/wrong-runtime-format.json"
run_deploy_expect_failure "unknown runtime format is rejected locally" no

reset_fixtures
printf '%s\n' '{"format":"portemon-runtime-v1","public_enabled":true,"public_hostname":null}' >"$TMP_DIR/fixtures/enabled-no-host.json"
RUNTIME_CONFIG="$TMP_DIR/fixtures/enabled-no-host.json"
run_deploy_expect_failure "enabled public mode without a hostname is rejected locally" no

for bad_hostname in \
  "https://service.example.com/path" \
  "service.example.com:8443" \
  "Service.Example.COM" \
  "*.example.com" \
  "192.0.2.1"; do
  reset_fixtures
  printf '{"format":"portemon-runtime-v1","public_enabled":true,"public_hostname":"%s"}\n' "$bad_hostname" >"$TMP_DIR/fixtures/bad-host-runtime.json"
  RUNTIME_CONFIG="$TMP_DIR/fixtures/bad-host-runtime.json"
  run_deploy_expect_failure "invalid public hostname $bad_hostname is rejected locally" no
done

reset_fixtures
run_deploy_expect_failure "valid fixtures reach the remote stage and stop on host trust failure" yes

reset_fixtures
RUNTIME_CONFIG="$ENABLED_RUNTIME"
run_deploy_expect_failure "valid public fixtures reach the remote stage and stop on host trust failure" yes

# --- App-scoped remote upgrade behavior ----------------------------
# The transferred remote script runs against fixture install roots
# with stub systemctl/curl/iptables and stub release binaries.
# The old-schema database (schema file = 1) must be checked and
# snapshotted by the *installed* binary, migrated by the new one,
# and only then pass the new binary's strict check. Unrelated host
# files and the operator's server.env must survive untouched, and
# no firewall command may run.
REMOTE_TMP="$TMP_DIR/remote-case"
mkdir -p "$REMOTE_TMP/opt/releases" "$REMOTE_TMP/etc/caddy" "$REMOTE_TMP/systemd" "$REMOTE_TMP/data" "$REMOTE_TMP/staging" "$REMOTE_TMP/stubbin"
SCHEMA_FILE="$REMOTE_TMP/data/schema-version"
printf '1\n' >"$SCHEMA_FILE"
export SCHEMA_FILE
BIN_LOG="$REMOTE_TMP/bin.log"
export STUB_BIN_LOG="$BIN_LOG"
: >"$BIN_LOG"
IPTABLES_LOG="$REMOTE_TMP/iptables.log"
export IPTABLES_LOG
: >"$IPTABLES_LOG"

OLD_COMMIT="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
NEW_COMMIT="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
OLD_DIR="$REMOTE_TMP/opt/releases/$OLD_COMMIT"
mkdir -p "$OLD_DIR"
cat >"$OLD_DIR/portemon-server" <<STUB
#!/usr/bin/env bash
printf 'old %s\n' "\$*" >>"\$STUB_BIN_LOG"
case "\$1" in
version) printf '{"commit":"%s","version":"0.1.0"}\n' "$OLD_COMMIT" ;;
db-check) [ "\$(cat "\$SCHEMA_FILE")" = "1" ] ;;
snapshot) mkdir -p "\$3" && printf 'schema=%s\n' "\$(cat "\$SCHEMA_FILE")" >>"\$STUB_BIN_LOG" && printf 'db' >"\$3/portemon.db" && printf '{}' >"\$3/manifest.json" ;;
migrate) exit 1 ;;
*) exit 1 ;;
esac
STUB
chmod +x "$OLD_DIR/portemon-server"
ln -s "$OLD_DIR" "$REMOTE_TMP/opt/current"

NEW_BINARY="$REMOTE_TMP/new-portemon-server"
cat >"$NEW_BINARY" <<STUB2
#!/usr/bin/env bash
printf 'new %s\n' "\$*" >>"\$STUB_BIN_LOG"
case "\$1" in
version) printf '{"commit":"%s","version":"0.2.0"}\n' "$NEW_COMMIT" ;;
db-check) [ "\$(cat "\$SCHEMA_FILE")" = "2" ] ;;
snapshot) mkdir -p "\$3" && printf 'db' >"\$3/portemon.db" && printf '{}' >"\$3/manifest.json" ;;
migrate) printf '2\n' >"\$SCHEMA_FILE" ;;
*) exit 1 ;;
esac
STUB2
chmod +x "$NEW_BINARY"
NEW_SHA="$(sha256sum "$NEW_BINARY" | cut -d ' ' -f 1)"
cat >"$REMOTE_TMP/staging/manifest.json" <<EOF
{
  "format": "portemon-release-v1",
  "commit": "$NEW_COMMIT",
  "version": "0.2.0",
  "go_version": "go1.27.5",
  "goos": "linux",
  "goarch": "amd64",
  "binary_sha256": "$NEW_SHA"
}
EOF
STAGE2="$REMOTE_TMP/stage2"
mkdir -p "$STAGE2"
cp "$NEW_BINARY" "$STAGE2/portemon-server"
cp "$REMOTE_TMP/staging/manifest.json" "$STAGE2/manifest.json"
tar -czf "$REMOTE_TMP/staging/release.tar.gz" -C "$STAGE2" portemon-server manifest.json
cat >"$REMOTE_TMP/staging/server.env" <<'EOF'
PORTEMON_MODE=production
PORTEMON_LISTEN=127.0.0.1:8080
PORTEMON_DATA_DIR=/var/lib/portemon
PORTEMON_PUBLIC_URL=https://staged.example.com
PORTEMON_LOG_LEVEL=info
EOF
printf '[Service]\nExecStart=/opt/portemon/current/portemon-server serve\n' >"$REMOTE_TMP/staging/portemon.service"
ARCHIVE_SHA="$(sha256sum "$REMOTE_TMP/staging/release.tar.gz" | cut -d ' ' -f 1)"
SCRIPT_SHA="$(sha256sum "$ROOT/deploy/remote-deploy.sh" | cut -d ' ' -f 1)"

cat >"$REMOTE_TMP/stubbin/systemctl" <<'STUB'
#!/usr/bin/env bash
printf 'systemctl %s\n' "$*" >>"$IPTABLES_LOG.systemctl"
exit 0
STUB
cat >"$REMOTE_TMP/stubbin/curl" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB
cat >"$REMOTE_TMP/stubbin/iptables" <<'STUB'
#!/usr/bin/env bash
printf 'iptables %s\n' "$*" >>"$IPTABLES_LOG"
exit 0
STUB
chmod +x "$REMOTE_TMP/stubbin/systemctl" "$REMOTE_TMP/stubbin/curl" "$REMOTE_TMP/stubbin/iptables"

printf 'PORTEMON_STORAGE_BUDGET_BYTES=12345\nPORTEMON_PUBLIC_URL=https://operator.example.com\n' >"$REMOTE_TMP/etc/server.env"
OPERATOR_ENV_SHA="$(sha256sum "$REMOTE_TMP/etc/server.env" | cut -d ' ' -f 1)"
printf 'unrelated site: keep me\n' >"$REMOTE_TMP/etc/caddy/Caddyfile"
CADDY_SHA="$(sha256sum "$REMOTE_TMP/etc/caddy/Caddyfile" | cut -d ' ' -f 1)"

# The script's flock target lives under the opt root.
if ! env PATH="$REMOTE_TMP/stubbin:$PATH" \
  PORTEMON_OPT_DIR="$REMOTE_TMP/opt" \
  PORTEMON_ETC_DIR="$REMOTE_TMP/etc" \
  PORTEMON_SYSTEMD_DIR="$REMOTE_TMP/systemd" \
  PORTEMON_DATA_DIR="$REMOTE_TMP/data" \
  bash "$ROOT/deploy/remote-deploy.sh" "$NEW_COMMIT" "0.2.0" amd64 "$ARCHIVE_SHA" "$SCRIPT_SHA" "$REMOTE_TMP/staging" >"$REMOTE_TMP/deploy.out" 2>&1; then
  printf '%s\n' "$(cat "$REMOTE_TMP/deploy.out")" >&2
  printf '%s\n' "$(cat "$BIN_LOG")" >&2
  fail "app-scoped remote deploy failed"
fi

line_of() {
  grep -n "^$1" "$BIN_LOG" | head -n 1 | cut -d: -f1
}
old_check="$(line_of 'old db-check')"
old_snap="$(line_of 'old snapshot')"
new_migrate="$(line_of 'new migrate')"
new_check="$(line_of 'new db-check')"
[ -n "$old_check" ] && [ -n "$old_snap" ] && [ -n "$new_migrate" ] && [ -n "$new_check" ] ||
  fail "deploy sequence missing steps: check=$old_check snap=$old_snap migrate=$new_migrate newcheck=$new_check (log: $(cat "$BIN_LOG"))"
[ "$old_check" -lt "$old_snap" ] && [ "$old_snap" -lt "$new_migrate" ] && [ "$new_migrate" -lt "$new_check" ] ||
  fail "deploy sequence out of order (log: $(cat "$BIN_LOG"))"
grep -q '^schema=1$' "$BIN_LOG" || fail "pre-upgrade snapshot was not taken at the old schema (log: $(cat "$BIN_LOG"))"
[ "$(readlink "$REMOTE_TMP/opt/current")" = "$REMOTE_TMP/opt/releases/$NEW_COMMIT" ] || fail "current symlink did not move to the new release"
[ "$(sha256sum "$REMOTE_TMP/etc/server.env" | cut -d ' ' -f 1)" = "$OPERATOR_ENV_SHA" ] || fail "operator server.env was regenerated"
[ "$(sha256sum "$REMOTE_TMP/etc/caddy/Caddyfile" | cut -d ' ' -f 1)" = "$CADDY_SHA" ] || fail "unrelated Caddyfile was modified"
[ ! -s "$IPTABLES_LOG" ] || fail "firewall commands ran during app deploy: $(cat "$IPTABLES_LOG")"
ls "$REMOTE_TMP"/data/pre-deploy/*/portemon.db >/dev/null 2>&1 || fail "pre-deploy snapshot missing"
printf 'ok: %s\n' "app-scoped upgrade: old check/snapshot, migrate, new strict check; host state untouched"

printf '\nall deploy checks passed\n'
