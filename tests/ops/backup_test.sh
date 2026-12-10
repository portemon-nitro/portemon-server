#!/usr/bin/env bash
set -euo pipefail

# Behavior checks for the composed backup workflow. The workflow is
# driven as a black box (run / maintain / status) against two local
# restic repositories, a real server binary, a real SQLite database
# with concurrent fixture writes, and a stubbed mount check. No cloud
# account, network, or production host is required. Repository
# locations, expected repository identities, regions, and credential
# file paths are supplied through the workflow's non-secret config
# fixture; passwords live only in separate fixture files.
#
# Environment honored by this harness:
#   RESTIC_BIN            path to the pinned restic binary (default: PATH)
#   PORTEMON_SERVER_BIN   server binary to drive (default: dist/, else go build)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
BACKUP="$ROOT/scripts/backup.sh"

if [ ! -x "$BACKUP" ]; then
  printf 'error: backup workflow is missing or not executable: %s\n' "$BACKUP" >&2
  exit 1
fi

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

command -v python3 >/dev/null 2>&1 || fail "python3 is required"
command -v sha256sum >/dev/null 2>&1 || fail "sha256sum is required"
command -v timeout >/dev/null 2>&1 || fail "timeout is required"

RESTIC_BIN="${RESTIC_BIN:-}"
if [ -z "$RESTIC_BIN" ]; then
  RESTIC_BIN="$(command -v restic || true)"
fi
[ -n "$RESTIC_BIN" ] && [ -x "$RESTIC_BIN" ] || fail "restic binary not found (set RESTIC_BIN or install the pinned restic)"

TMP_DIR="$(mktemp -d)"
SERVER_PID=""
cleanup() {
  if [ -n "$SERVER_PID" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

mkdir -p "$TMP_DIR/bin" "$TMP_DIR/credentials" "$TMP_DIR/repos"

# --- server binary -------------------------------------------------
SERVER_BIN="${PORTEMON_SERVER_BIN:-}"
if [ -z "$SERVER_BIN" ] && [ -x "$ROOT/dist/portemon-server" ]; then
  SERVER_BIN="$ROOT/dist/portemon-server"
fi
if [ -z "$SERVER_BIN" ]; then
  command -v go >/dev/null 2>&1 || fail "go is required to build the server binary when dist/portemon-server is absent"
  SERVER_BIN="$TMP_DIR/bin/portemon-server"
  (cd "$ROOT" && CGO_ENABLED=0 go build -o "$SERVER_BIN" ./cmd/portemon-server) || fail "building the server binary failed"
fi
[ -x "$SERVER_BIN" ] || fail "server binary is not executable: $SERVER_BIN"
# The server rejects unknown PORTEMON_* variables; do not leak the
# harness's own binary-selection variable into server subprocesses.
unset PORTEMON_SERVER_BIN

# --- python helpers ------------------------------------------------
cat >"$TMP_DIR/status_get.py" <<'PY'
import json
import sys

path, target, field = sys.argv[1], sys.argv[2], sys.argv[3]
text = open(path).read().strip()
objects = []
if text:
    try:
        objects = [json.loads(text)]
    except json.JSONDecodeError:
        for line in text.splitlines():
            line = line.strip()
            if line:
                try:
                    objects.append(json.loads(line))
                except json.JSONDecodeError:
                    pass

ALIASES = {
    "oci": {"oci", "object_storage", "oci_object_storage", "objectstorage", "oracle"},
    "b2": {"b2", "backblaze", "backblaze_b2"},
}

def canon(name):
    return str(name).strip().lower()

def wanted(name):
    c = canon(name)
    for group, names in ALIASES.items():
        if c in names:
            return group
    return None

def collect(obj, out):
    if isinstance(obj, dict):
        keys = {canon(k): k for k in obj}
        grouped = False
        for key in list(obj):
            group = wanted(key)
            if group and isinstance(obj[key], dict):
                out[group] = obj[key]
                grouped = True
        if grouped:
            return
        if "targets" in obj and isinstance(obj["targets"], list):
            for item in obj["targets"]:
                collect(item, out)
            return
        for name_field in ("target", "name", "destination", "repository", "id"):
            if name_field in obj:
                group = wanted(obj[name_field])
                if group:
                    out[group] = obj
                    return
        return
    if isinstance(obj, list):
        for item in obj:
            collect(item, out)

records = {}
for obj in objects:
    collect(obj, records)

record = records.get(target)
if record is None:
    sys.exit(f"no status record for target {target!r}; targets present: {sorted(records)}")
value = record.get(field)
if value is None:
    print("")
else:
    print(value)
PY

cat >"$TMP_DIR/snaps.py" <<'PY'
import json
import sys

mode = sys.argv[1]
path = sys.argv[2] if len(sys.argv) > 2 else ""
snaps = [] if mode in ("ls-basenames", "backup-id") else json.load(open(path))

def basenames_from_ls(lines):
    names = set()
    for line in lines:
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(obj, dict) and obj.get("type") == "file":
            names.add(obj.get("name", ""))
    return sorted(names)

if mode == "count":
    print(len(snaps))
elif mode == "ids":
    for snap in snaps:
        print(snap["id"])
elif mode == "newest":
    if not snaps:
        sys.exit("no snapshots")
    print(max(snaps, key=lambda s: s["time"])["id"])
elif mode == "contains":
    want = sys.argv[3]
    sys.exit(0 if any(s["id"] == want for s in snaps) else 1)
elif mode == "min-age-days":
    # Prints the age in days (float) of the oldest snapshot time.
    import datetime
    if not snaps:
        sys.exit("no snapshots")
    def parse(t):
        return datetime.datetime.fromisoformat(t.replace("Z", "+00:00"))
    oldest = min(parse(s["time"]) for s in snaps)
    now = datetime.datetime.now(datetime.timezone.utc)
    print((now - oldest).total_seconds() / 86400)
elif mode == "ls-basenames":
    print(" ".join(basenames_from_ls(open(path).read().splitlines())))
elif mode == "backup-id":
    # stdin: restic backup --json output (JSON lines).
    found = ""
    for line in sys.stdin.read().splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except json.JSONDecodeError:
            continue
        if isinstance(obj, dict) and obj.get("snapshot_id"):
            found = obj["snapshot_id"]
    if not found:
        sys.exit("no snapshot_id in backup output")
    print(found)
else:
    sys.exit(f"unknown mode {mode}")
PY

cat >"$TMP_DIR/age_status.py" <<'PY'
import datetime
import json
import os
import sys

root, hours = sys.argv[1], float(sys.argv[2])
stale_at = datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(hours=hours)
stale_text = stale_at.strftime("%Y-%m-%dT%H:%M:%SZ")

def walk(obj):
    changed = False
    if isinstance(obj, dict):
        value = obj.get("last_success_at")
        if isinstance(value, str) and value:
            obj["last_success_at"] = stale_text
            changed = True
        for item in obj.values():
            changed = walk(item) or changed
    elif isinstance(obj, list):
        for item in obj:
            changed = walk(item) or changed
    return changed

updated = 0
for dirpath, _dirnames, filenames in os.walk(root):
    for name in filenames:
        if not name.endswith(".json"):
            continue
        path = os.path.join(dirpath, name)
        try:
            with open(path) as handle:
                obj = json.load(handle)
        except (OSError, json.JSONDecodeError):
            continue
        if walk(obj):
            tmp = path + ".tmp-age"
            with open(tmp, "w") as handle:
                json.dump(obj, handle)
                handle.write("\n")
            os.replace(tmp, path)
            updated += 1
print(updated)
PY

cat >"$TMP_DIR/fixture_db.py" <<'PY'
import sqlite3
import sys
import time

mode, path = sys.argv[1], sys.argv[2]

def connect():
    return sqlite3.connect(path, timeout=30)

if mode == "seed":
    db = connect()
    try:
        db.execute("CREATE TABLE IF NOT EXISTS backup_fixture (a INTEGER NOT NULL, b INTEGER NOT NULL)")
        db.execute("INSERT INTO backup_fixture (a, b) SELECT 0, 0 WHERE NOT EXISTS (SELECT 1 FROM backup_fixture)")
        db.commit()
    finally:
        db.close()
elif mode == "write-until-stopped":
    stop_path = sys.argv[3]
    import os
    db = connect()
    try:
        row = db.execute("SELECT COALESCE(MAX(a), -1) FROM backup_fixture").fetchone()
        n = int(row[0]) + 1
        while not os.path.exists(stop_path):
            db.execute("INSERT INTO backup_fixture (a, b) VALUES (?, ?)", (n, n))
            db.commit()
            n += 1
            time.sleep(0.02)
    finally:
        db.close()
elif mode == "check-rows":
    db = connect()
    try:
        rows = db.execute("SELECT a, b FROM backup_fixture ORDER BY a").fetchall()
    finally:
        db.close()
    if not rows:
        sys.exit("fixture table is empty")
    expected = list(range(len(rows)))
    actual = [r[0] for r in rows]
    if actual != expected:
        sys.exit(f"fixture rows are not a contiguous prefix: first={actual[:5]} count={len(actual)}")
    if any(a != b for a, b in rows):
        sys.exit("fixture pair invariant violated")
    print(len(rows))
elif mode == "dump-rows":
    db = connect()
    try:
        rows = db.execute("SELECT a, b FROM backup_fixture ORDER BY a").fetchall()
    finally:
        db.close()
    for a, b in rows:
        print(f"{a},{b}")
else:
    sys.exit(f"unknown mode {mode}")
PY

cat >"$TMP_DIR/http_probe.py" <<'PY'
import json
import sys
import urllib.error
import urllib.request

mode, url = sys.argv[1], sys.argv[2]
try:
    with urllib.request.urlopen(url, timeout=5) as resp:
        body = resp.read().decode()
        code = resp.status
except urllib.error.HTTPError as err:
    body = err.read().decode()
    code = err.code
except OSError as err:
    print(f"connection failed: {err}", file=sys.stderr)
    sys.exit(1)

if mode == "code":
    print(code)
elif mode == "info-field":
    print(json.loads(body)[sys.argv[3]])
else:
    sys.exit(f"unknown mode {mode}")
PY

cat >"$TMP_DIR/free_port.py" <<'PY'
import socket

sock = socket.socket()
sock.bind(("127.0.0.1", 0))
print(sock.getsockname()[1])
sock.close()
PY

# --- mount-guard stub (findmnt answers from the UUID fixture file) -
cat >"$TMP_DIR/bin/findmnt" <<'STUB'
#!/usr/bin/env bash
set -u
printf '%s\n' "$(cat "${PORTEMON_DATA_VOLUME_UUID_FILE:?}")"
STUB
chmod +x "$TMP_DIR/bin/findmnt"

RESTIC_DIR="$(dirname "$RESTIC_BIN")"
case ":$PATH:" in
*":$RESTIC_DIR:"*) ;;
*) export PATH="$RESTIC_DIR:$TMP_DIR/bin:$PATH" ;;
esac
export PATH="$TMP_DIR/bin:$PATH"

# --- fixtures ------------------------------------------------------
DATA_DIR="$TMP_DIR/data"
mkdir -p "$DATA_DIR"
printf 'keep-me\n' >"$TMP_DIR/recovery-sentinel.txt"
mkdir -p "$DATA_DIR/recovery"
cp "$TMP_DIR/recovery-sentinel.txt" "$DATA_DIR/recovery/keep.txt"

VOLUME_UUID="123e4567-e89b-12d3-a456-426614174000"
UUID_FILE="$TMP_DIR/data-volume.uuid"
printf '%s\n' "$VOLUME_UUID" >"$UUID_FILE"

printf 'test-oci-key-id-value\n' >"$TMP_DIR/credentials/oci-key-id"
printf 'test-oci-secret-key-value\n' >"$TMP_DIR/credentials/oci-secret-key"
printf 'test-oci-repository-password\n' >"$TMP_DIR/credentials/oci-password"
printf 'test-b2-key-id-value\n' >"$TMP_DIR/credentials/b2-key-id"
printf 'test-b2-secret-key-value\n' >"$TMP_DIR/credentials/b2-secret-key"
printf 'test-b2-repository-password\n' >"$TMP_DIR/credentials/b2-password"

REPO_OCI="$TMP_DIR/repos/oci"
REPO_B2="$TMP_DIR/repos/b2"
CONFIG_FILE="$TMP_DIR/backup-config"
LISTEN_ADDR="127.0.0.1:$(python3 "$TMP_DIR/free_port.py")"
SERVICE_ID=""

restic_cmd() {
  local repo="$1" password_file="$2"
  shift 2
  local password
  password="$(cat "$password_file")"
  RESTIC_REPOSITORY="$repo" RESTIC_PASSWORD="$password" "$RESTIC_BIN" -r "$repo" "$@"
}

repo_id() {
  local repo="$1" password_file="$2"
  restic_cmd "$repo" "$password_file" cat config | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])'
}

write_config() {
  local oci_id="$1" b2_id="$2"
  cat >"$CONFIG_FILE" <<EOF
oci_repository=$REPO_OCI
oci_repository_id=$oci_id
oci_region=test-region-oci
oci_key_id_file=$TMP_DIR/credentials/oci-key-id
oci_secret_key_file=$TMP_DIR/credentials/oci-secret-key
oci_password_file=$TMP_DIR/credentials/oci-password
b2_repository=$REPO_B2
b2_repository_id=$b2_id
b2_region=test-region-b2
b2_key_id_file=$TMP_DIR/credentials/b2-key-id
b2_secret_key_file=$TMP_DIR/credentials/b2-secret-key
b2_password_file=$TMP_DIR/credentials/b2-password
EOF
}

backup_mode() {
  local mode="$1"
  local out_file="$2"
  if timeout 300 env \
    PORTEMON_MODE=development \
    PORTEMON_DATA_DIR="$DATA_DIR" \
    PORTEMON_BACKUP_CONFIG="$CONFIG_FILE" \
    BACKUP_CONFIG="$CONFIG_FILE" \
    PORTEMON_BACKUP_CONFIG_FILE="$CONFIG_FILE" \
    PORTEMON_SERVER_BIN="$SERVER_BIN" \
    SERVER_BIN="$SERVER_BIN" \
    PORTEMON_BIN="$SERVER_BIN" \
    PORTEMON_DATA_VOLUME_MOUNT="$DATA_DIR" \
    PORTEMON_DATA_MOUNT="$DATA_DIR" \
    PORTEMON_DATA_VOLUME_UUID_FILE="$UUID_FILE" \
    PORTEMON_BACKUP_USER="$(id -un)" \
    BACKUP_USER="$(id -un)" \
    "$BACKUP" "$mode" >"$out_file" 2>&1; then
    return 0
  else
    return $?
  fi
}

server_env() {
  env PORTEMON_MODE=development PORTEMON_DATA_DIR="$DATA_DIR" PORTEMON_LISTEN="$LISTEN_ADDR" PORTEMON_LOG_LEVEL=info "$@"
}

http_code() {
  python3 "$TMP_DIR/http_probe.py" code "$1" 2>/dev/null || printf '000'
}

wait_ready() {
  local label="$1"
  local tries=0
  while [ "$tries" -lt 100 ]; do
    if [ "$(http_code "http://$LISTEN_ADDR/readyz")" = "200" ]; then
      return 0
    fi
    tries=$((tries + 1))
    sleep 0.1
  done
  fail "$label: server never became ready"
}

status_field() {
  local target="$1" field="$2"
  python3 "$TMP_DIR/status_get.py" "$TMP_DIR/status.out" "$target" "$field"
}

refresh_status() {
  # Capture status output and its exit code without aborting the test.
  STATUS_EXIT=0
  backup_mode status "$TMP_DIR/status.out" || STATUS_EXIT=$?
}

app_count() {
  local repo="$1" password_file="$2"
  restic_cmd "$repo" "$password_file" snapshots --json --host "portemon-$SERVICE_ID" --tag application >"$TMP_DIR/snaps.json" || fail "listing snapshots in $repo failed"
  python3 "$TMP_DIR/snaps.py" count "$TMP_DIR/snaps.json"
}

assert_secret_absent() {
  local label="$1"
  local secret
  for secret in \
    "$(cat "$TMP_DIR/credentials/oci-password")" \
    "$(cat "$TMP_DIR/credentials/b2-password")" \
    "$(cat "$TMP_DIR/credentials/oci-secret-key")" \
    "$(cat "$TMP_DIR/credentials/b2-secret-key")"; do
    if grep -R -F -q -- "$secret" "$TMP_DIR/restored-oci" "$TMP_DIR/restored-b2" "$TMP_DIR/status.out" 2>/dev/null; then
      fail "$label: a credential value leaked into a restored copy or status output"
    fi
  done
}

RESTORED_SNAP_DIR=""
restore_and_verify() {
  local label="$1" repo="$2" password_file="$3" snap_id="$4" dest="$5"
  rm -rf "$dest"
  restic_cmd "$repo" "$password_file" restore "$snap_id" --target "$dest" >"$TMP_DIR/restore.out" 2>&1 || fail "$label: restic restore failed ($(cat "$TMP_DIR/restore.out"))"
  restic_cmd "$repo" "$password_file" ls "$snap_id" --json >"$TMP_DIR/ls.json" 2>/dev/null || fail "$label: restic ls failed"
  local basenames
  basenames="$(python3 "$TMP_DIR/snaps.py" ls-basenames "$TMP_DIR/ls.json")"
  if [ "$basenames" != "manifest.json portemon.db" ]; then
    fail "$label: snapshot file set is '$basenames', want exactly manifest.json and portemon.db"
  fi
  local manifest_path
  manifest_path="$(find "$dest" -name manifest.json -type f -print -quit)"
  [ -n "$manifest_path" ] || fail "$label: restored snapshot has no manifest.json"
  RESTORED_SNAP_DIR="$(dirname "$manifest_path")"
  local db_path="$RESTORED_SNAP_DIR/portemon.db"
  [ -f "$db_path" ] || fail "$label: restored snapshot has no portemon.db beside its manifest"
  local manifest_hash db_hash manifest_service
  manifest_hash="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["db_sha256"])' "$manifest_path")"
  manifest_service="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["service_id"])' "$manifest_path")"
  db_hash="$(sha256sum "$db_path" | cut -d ' ' -f 1)"
  [ "$db_hash" = "$manifest_hash" ] || fail "$label: restored database hash does not match its manifest"
  [ "$manifest_service" = "$SERVICE_ID" ] || fail "$label: restored service_id '$manifest_service' != live '$SERVICE_ID'"
  if ! env PORTEMON_MODE=development PORTEMON_DATA_DIR="$RESTORED_SNAP_DIR" "$SERVER_BIN" db-check >"$TMP_DIR/dbcheck.out" 2>&1; then
    fail "$label: restored snapshot fails db-check ($(cat "$TMP_DIR/dbcheck.out"))"
  fi
  python3 "$TMP_DIR/fixture_db.py" check-rows "$db_path" >/dev/null || fail "$label: restored fixture rows are inconsistent"
}

expect_backup_run() {
  local label="$1" want="$2" # want: ok|fail
  local status=0
  backup_mode run "$TMP_DIR/backup.out" || status=$?
  if [ "$want" = "ok" ] && [ "$status" -ne 0 ]; then
    printf '%s\n' "$(cat "$TMP_DIR/backup.out")" >&2
    fail "$label: expected backup success, got exit $status"
  fi
  if [ "$want" = "fail" ] && [ "$status" -eq 0 ]; then
    fail "$label: expected backup failure, got exit 0"
  fi
  printf 'ok: %s (exit %s)\n' "$label" "$status"
}

# --- lifecycle: init, seed, serve ----------------------------------
server_env "$SERVER_BIN" init >"$TMP_DIR/init.out" 2>&1 || fail "init failed ($(cat "$TMP_DIR/init.out"))"
python3 "$TMP_DIR/fixture_db.py" seed "$DATA_DIR/portemon.db" || fail "seeding fixture rows failed"

server_env "$SERVER_BIN" serve >"$TMP_DIR/server.log" 2>&1 &
SERVER_PID=$!
wait_ready "initial serve"
SERVICE_ID="$(python3 "$TMP_DIR/http_probe.py" info-field "http://$LISTEN_ADDR/v1/info" service_id)" || fail "reading service_id from /v1/info failed"
[ -n "$SERVICE_ID" ] || fail "empty service_id from /v1/info"
printf 'ok: %s is serving (service %s)\n' "test server" "$SERVICE_ID"

restic_cmd "$REPO_OCI" "$TMP_DIR/credentials/oci-password" init --quiet >/dev/null 2>&1 || fail "initializing the first local repository failed"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" init --quiet >/dev/null 2>&1 || fail "initializing the second local repository failed"
write_config "$(repo_id "$REPO_OCI" "$TMP_DIR/credentials/oci-password")" "$(repo_id "$REPO_B2" "$TMP_DIR/credentials/b2-password")"

# --- first backup under concurrent writes --------------------------
WRITER_STOP="$TMP_DIR/stop-writer"
python3 "$TMP_DIR/fixture_db.py" write-until-stopped "$DATA_DIR/portemon.db" "$WRITER_STOP" >"$TMP_DIR/writer.out" 2>&1 &
WRITER_PID=$!
expect_backup_run "first backup run under concurrent writes" ok
touch "$WRITER_STOP"
wait "$WRITER_PID" || fail "fixture writer failed ($(cat "$TMP_DIR/writer.out"))"

refresh_status
[ "$STATUS_EXIT" -eq 0 ] || fail "status after a successful backup exited $STATUS_EXIT ($(cat "$TMP_DIR/status.out"))"
for target in oci b2; do
  outcome="$(status_field "$target" outcome)"
  case "$(printf '%s' "$outcome" | tr '[:upper:]' '[:lower:]')" in
  *success* | *ok*) ;;
  *) fail "status for $target after success has outcome '$outcome'" ;;
  esac
  [ -n "$(status_field "$target" last_success_at)" ] || fail "status for $target has no last_success_at after success"
  [ -n "$(status_field "$target" snapshot_created_at)" ] || fail "status for $target has no snapshot_created_at after success"
  [ -n "$(status_field "$target" restic_snapshot_id)" ] || fail "status for $target has no restic_snapshot_id after success"
  [ -z "$(status_field "$target" error_code)" ] || fail "status for $target carries an error_code after success"
done
printf 'ok: %s\n' "per-target status reports success with snapshot identities"

[ "$(app_count "$REPO_OCI" "$TMP_DIR/credentials/oci-password")" = "1" ] || fail "first repository does not hold exactly one application snapshot after one backup"
[ "$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")" = "1" ] || fail "second repository does not hold exactly one application snapshot after one backup"

OCI_SNAP="$(status_field oci restic_snapshot_id)"
B2_SNAP="$(status_field b2 restic_snapshot_id)"
restic_cmd "$REPO_OCI" "$TMP_DIR/credentials/oci-password" snapshots --json >"$TMP_DIR/snaps.json"
python3 "$TMP_DIR/snaps.py" contains "$TMP_DIR/snaps.json" "$OCI_SNAP" || fail "status snapshot id for the first target is not in its repository"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" snapshots --json >"$TMP_DIR/snaps.json"
python3 "$TMP_DIR/snaps.py" contains "$TMP_DIR/snaps.json" "$B2_SNAP" || fail "status snapshot id for the second target is not in its repository"

restore_and_verify "first target restore" "$REPO_OCI" "$TMP_DIR/credentials/oci-password" "$OCI_SNAP" "$TMP_DIR/restored-oci"
OCI_ROWS="$(python3 "$TMP_DIR/fixture_db.py" dump-rows "$RESTORED_SNAP_DIR/portemon.db")"
OCI_HASH="$(sha256sum "$RESTORED_SNAP_DIR/portemon.db" | cut -d ' ' -f 1)"
restore_and_verify "second target restore" "$REPO_B2" "$TMP_DIR/credentials/b2-password" "$B2_SNAP" "$TMP_DIR/restored-b2"
B2_ROWS="$(python3 "$TMP_DIR/fixture_db.py" dump-rows "$RESTORED_SNAP_DIR/portemon.db")"
B2_HASH="$(sha256sum "$RESTORED_SNAP_DIR/portemon.db" | cut -d ' ' -f 1)"
[ "$OCI_HASH" = "$B2_HASH" ] || fail "the two destinations hold different database bytes for the same completed snapshot"
[ "$OCI_ROWS" = "$B2_ROWS" ] || fail "the two destinations restored different fixture rows"
printf 'ok: %s\n' "both destinations restore the identical completed snapshot"

refresh_status
[ "$STATUS_EXIT" -eq 0 ] || fail "status-only invocation exited $STATUS_EXIT"
[ "$(app_count "$REPO_OCI" "$TMP_DIR/credentials/oci-password")" = "1" ] || fail "status invocation wrote to the first repository"
[ "$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")" = "1" ] || fail "status invocation wrote to the second repository"
printf 'ok: %s\n' "status performs no remote writes"

assert_secret_absent "first backup"
[ "$(http_code "http://$LISTEN_ADDR/readyz")" = "200" ] || fail "readiness lost after a successful backup"
printf 'ok: %s\n' "no credentials in restored copies or status, readiness intact"

# --- stale detection ------------------------------------------------
aged_count="$(python3 "$TMP_DIR/age_status.py" "$DATA_DIR" 4)"
[ "$aged_count" -ge 1 ] 2>/dev/null || fail "no status records were found under the data directory to age"
refresh_status
[ "$STATUS_EXIT" -ne 0 ] || fail "status reported healthy with last successes older than the stale threshold"
printf 'ok: %s\n' "stale success is reported as unhealthy"

# --- failure isolation: second target has the wrong identity -------
AGED_B2_SUCCESS="$(status_field b2 last_success_at)"
AGED_B2_SNAP="$(status_field b2 restic_snapshot_id)"
mv "$REPO_B2" "$REPO_B2.orig"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" init --quiet >/dev/null 2>&1 || fail "creating the wrong-identity repository failed"
expect_backup_run "backup with a wrong-identity second target" fail
[ "$(app_count "$REPO_OCI" "$TMP_DIR/credentials/oci-password")" = "2" ] || fail "healthy first target did not receive a snapshot while the second target failed"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" snapshots --json >"$TMP_DIR/snaps.json"
[ "$(python3 "$TMP_DIR/snaps.py" count "$TMP_DIR/snaps.json")" = "0" ] || fail "wrong-identity repository received application data"
refresh_status
[ "$STATUS_EXIT" -ne 0 ] || fail "status did not report the failed target"
[ "$(status_field b2 last_success_at)" = "$AGED_B2_SUCCESS" ] || fail "failed target last_success_at advanced despite the failure"
[ "$(status_field b2 restic_snapshot_id)" = "$AGED_B2_SNAP" ] || fail "failed target restic_snapshot_id advanced despite the failure"
[ -n "$(status_field b2 error_code)" ] || fail "failed target carries no sanitized error_code"
case "$(status_field b2 outcome | tr '[:upper:]' '[:lower:]')" in
*success* | *ok*) fail "failed target still reports a success outcome" ;;
esac
[ -n "$(status_field oci last_success_at)" ] || fail "healthy target lost its success record"
[ "$(status_field oci last_success_at)" != "$AGED_B2_SUCCESS" ] || fail "healthy target success was not advanced by the isolated run"
[ "$(http_code "http://$LISTEN_ADDR/readyz")" = "200" ] || fail "readiness lost while a backup destination was down"
printf 'ok: %s\n' "wrong-identity second target is isolated and its status stays truthful"

# Role reversal: first target presents a wrong repository identity,
# second target healthy. (A repository path replaced by a plain file
# makes restic retry with long backoff instead of failing promptly,
# so wrong identity is the deterministic unavailable fixture.)
rm -rf "$REPO_B2"
mv "$REPO_B2.orig" "$REPO_B2"
aged_count="$(python3 "$TMP_DIR/age_status.py" "$DATA_DIR" 4)"
[ "$aged_count" -ge 1 ] 2>/dev/null || fail "status records missing before role reversal"
refresh_status
AGED_OCI_SUCCESS="$(status_field oci last_success_at)"
AGED_OCI_SNAP="$(status_field oci restic_snapshot_id)"
B2_before="$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")"
mv "$REPO_OCI" "$REPO_OCI.orig"
restic_cmd "$REPO_OCI" "$TMP_DIR/credentials/oci-password" init --quiet >/dev/null 2>&1 || fail "creating the wrong-identity first repository failed"
expect_backup_run "backup with a wrong-identity first target" fail
B2_after="$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")"
[ "$B2_after" = "$((B2_before + 1))" ] || fail "healthy second target did not receive a snapshot while the first target failed (before=$B2_before after=$B2_after)"
restic_cmd "$REPO_OCI" "$TMP_DIR/credentials/oci-password" snapshots --json >"$TMP_DIR/snaps.json"
[ "$(python3 "$TMP_DIR/snaps.py" count "$TMP_DIR/snaps.json")" = "0" ] || fail "wrong-identity first repository received application data"
refresh_status
[ "$STATUS_EXIT" -ne 0 ] || fail "status did not report the failed first target"
[ "$(status_field oci last_success_at)" = "$AGED_OCI_SUCCESS" ] || fail "failed target last_success_at advanced despite the failure"
[ "$(status_field oci restic_snapshot_id)" = "$AGED_OCI_SNAP" ] || fail "failed target restic_snapshot_id advanced despite the failure"
[ -n "$(status_field oci error_code)" ] || fail "failed target carries no error_code"
printf 'ok: %s\n' "wrong-identity first target is isolated with the second target succeeding"
rm -rf "$REPO_OCI"
mv "$REPO_OCI.orig" "$REPO_OCI"

# Local staging stays bounded and recovery material is never swept up.
runs_dir="$DATA_DIR/backup-staging/runs"
run_count=0
if [ -d "$runs_dir" ]; then
  for entry in "$runs_dir"/*; do
    [ -f "$entry/manifest.json" ] && run_count=$((run_count + 1))
  done
fi
[ "$run_count" -le 2 ] || fail "local backup staging holds $run_count completed runs, want at most 2"
[ "$(cat "$DATA_DIR/recovery/keep.txt")" = "keep-me" ] || fail "backup workflow disturbed retained recovery material"
printf 'ok: %s\n' "local staging is bounded and recovery material is untouched"

# --- retention under a stable application group ---------------------
SEED_SRC="$TMP_DIR/restored-b2"
seed_manifest="$(find "$SEED_SRC" -name manifest.json -type f -print -quit)"
SEED_DIR="$(dirname "$seed_manifest")"
mkdir -p "$TMP_DIR/seed-a" "$TMP_DIR/seed-b"
cp "$SEED_DIR/portemon.db" "$SEED_DIR/manifest.json" "$TMP_DIR/seed-a/"
cp "$SEED_DIR/portemon.db" "$SEED_DIR/manifest.json" "$TMP_DIR/seed-b/"

python3 - >"$TMP_DIR/seed-times.txt" <<'PY'
import datetime

now = datetime.datetime.now()
def fmt(moment):
    return moment.strftime("%Y-%m-%d %H:%M:%S")

for hours in range(1, 31):
    print(fmt(now - datetime.timedelta(hours=hours, minutes=30)))
noon = now.replace(hour=12, minute=0, second=0, microsecond=0)
for days in range(2, 12):
    print(fmt(noon - datetime.timedelta(days=days)))
for days in (14, 21, 28, 35, 42, 49):
    print(fmt(noon - datetime.timedelta(days=days)))
PY

seed_index=0
OLDEST_WEEKLY_ID=""
while IFS= read -r stamp; do
  seed_index=$((seed_index + 1))
  if [ $((seed_index % 2)) -eq 0 ]; then
    src="$TMP_DIR/seed-b"
  else
    src="$TMP_DIR/seed-a"
  fi
  out="$(restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" backup --json --host "portemon-$SERVICE_ID" --tag application --time "$stamp" "$src/portemon.db" "$src/manifest.json" 2>/dev/null)" || fail "seeding a retention snapshot at $stamp failed"
  if [ "$seed_index" -eq 46 ]; then
    OLDEST_WEEKLY_ID="$(printf '%s\n' "$out" | python3 "$TMP_DIR/snaps.py" backup-id)" || fail "could not read seeded snapshot id"
  fi
done <"$TMP_DIR/seed-times.txt"
[ "$seed_index" -eq 46 ] || fail "seeded $seed_index retention timestamps, want 46"

recovery_stamp="$(python3 -c 'import datetime; print((datetime.datetime.now() - datetime.timedelta(days=60)).strftime("%Y-%m-%d %H:%M:%S"))')"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" backup --host "portemon-$SERVICE_ID" --tag recovery-kit --time "$recovery_stamp" "$TMP_DIR/seed-a/portemon.db" "$TMP_DIR/seed-a/manifest.json" >/dev/null 2>&1 || fail "seeding the separately tagged snapshot failed"

before_maintain="$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")"
if ! backup_mode maintain "$TMP_DIR/maintain.out"; then
  printf '%s\n' "$(cat "$TMP_DIR/maintain.out")" >&2
  fail "maintenance run failed"
fi
after_maintain="$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")"
[ "$after_maintain" -le 35 ] || fail "application retention kept $after_maintain snapshots, want at most 24 hourly + 7 daily + 4 weekly"
[ "$after_maintain" -lt "$before_maintain" ] || fail "maintenance did not prune the application group ($before_maintain -> $after_maintain)"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" snapshots --json --tag recovery-kit >"$TMP_DIR/snaps.json"
[ "$(python3 "$TMP_DIR/snaps.py" count "$TMP_DIR/snaps.json")" = "1" ] || fail "maintenance touched the separately tagged snapshot"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" snapshots --json --host "portemon-$SERVICE_ID" --tag application >"$TMP_DIR/snaps.json"
if [ -n "$OLDEST_WEEKLY_ID" ] && python3 "$TMP_DIR/snaps.py" contains "$TMP_DIR/snaps.json" "$OLDEST_WEEKLY_ID"; then
  fail "the oldest weekly application snapshot survived retention"
fi
oldest_age="$(python3 "$TMP_DIR/snaps.py" min-age-days "$TMP_DIR/snaps.json")"
python3 -c 'import sys; sys.exit(0 if float(sys.argv[1]) < 40 else 1)' "$oldest_age" || fail "retained application snapshots reach $oldest_age days back, beyond the weekly policy"
newest_id="$(python3 "$TMP_DIR/snaps.py" newest "$TMP_DIR/snaps.json")"
python3 "$TMP_DIR/snaps.py" contains "$TMP_DIR/snaps.json" "$newest_id" || fail "newest application snapshot was pruned"
restore_and_verify "retained snapshot restore" "$REPO_B2" "$TMP_DIR/credentials/b2-password" "$newest_id" "$TMP_DIR/restored-retained"
restic_cmd "$REPO_B2" "$TMP_DIR/credentials/b2-password" check >/dev/null 2>&1 || fail "repository integrity check failed after maintenance"
printf 'ok: %s\n' "retention prunes only the stable application group and keeps retained data valid"

# A further run from a fresh staging directory plus maintenance must
# not grow a new retention group.
expect_backup_run "backup run after retention seeding" ok
if ! backup_mode maintain "$TMP_DIR/maintain.out"; then
  printf '%s\n' "$(cat "$TMP_DIR/maintain.out")" >&2
  fail "second maintenance run failed"
fi
final_count="$(app_count "$REPO_B2" "$TMP_DIR/credentials/b2-password")"
[ "$final_count" -le 35 ] || fail "application group grew to $final_count snapshots across staging-path changes, want at most 35"
printf 'ok: %s\n' "retention group stays stable across runs"

assert_secret_absent "retention phase"
if [ "$(cat "$DATA_DIR/recovery/keep.txt")" != "keep-me" ]; then
  fail "maintenance disturbed retained recovery material"
fi

kill "$SERVER_PID" 2>/dev/null || true
wait "$SERVER_PID" 2>/dev/null || true
SERVER_PID=""

printf '\nall backup workflow checks passed\n'
