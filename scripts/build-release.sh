#!/usr/bin/env bash
set -euo pipefail

# Build reproducible Linux release artifacts for amd64 and arm64 from
# the exact current commit. The source tree must be clean. Each
# archive contains the binary and its manifest at the archive root;
# identical source and toolchain produce identical archive bytes.
#
# Usage: build-release.sh [--version VERSION]
# The release version defaults to PORTEMON_RELEASE_VERSION when set,
# otherwise 0.1.0. Artifacts are written under dist/ only after both
# architectures build successfully.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

version="${PORTEMON_RELEASE_VERSION:-0.1.0}"
while [ "$#" -gt 0 ]; do
  case "$1" in
  --version)
    [ "$#" -ge 2 ] || fail "usage: build-release.sh [--version VERSION]"
    version="$2"
    shift 2
    ;;
  *)
    fail "usage: build-release.sh [--version VERSION]"
    ;;
  esac
done
[ -n "$version" ] || fail "release version must not be empty"
case "$version" in
*[[:space:]/*]*) fail "release version must not contain whitespace or slashes" ;;
esac

require_tools go python3 tar sha256sum git

cd "$ROOT"

dirty="$(git status --porcelain)"
if [ -n "$dirty" ]; then
  fail "release source tree is dirty; commit the release source first"
fi
commit="$(git rev-parse HEAD)"
source_date_epoch="$(git show -s --format=%ct HEAD)"
go_version="$(go version | awk '{print $3}')"
case "$go_version" in
go*) ;;
*) fail "cannot determine the Go toolchain version" ;;
esac

case "$(uname -m)" in
x86_64) host_arch=amd64 ;;
aarch64 | arm64) host_arch=arm64 ;;
*) fail "unsupported build host architecture: $(uname -m)" ;;
esac

dist_dir="$ROOT/dist"
mkdir -p "$ROOT/.cache"
staging="$(mktemp -d "$ROOT/.cache/build-release.XXXXXX")"
trap 'rm -rf "$staging"' EXIT

printf 'building portemon-server %s from commit %s\n' "$version" "$commit"

for arch in amd64 arm64; do
  work="$staging/$arch"
  mkdir -p "$work"
  binary="$work/portemon-server"
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOFLAGS="-mod=readonly" \
    go build -trimpath -buildvcs=false \
    -ldflags "-s -w -X main.version=$version -X main.commit=$commit" \
    -o "$binary" ./cmd/portemon-server

  if [ "$arch" = "$host_arch" ]; then
    identity="$("$binary" version)"
    printf '%s' "$identity" | python3 -c '
import json
import sys

expected_version = sys.argv[1]
expected_commit = sys.argv[2]
expected_go = sys.argv[3]
data = json.load(sys.stdin)
if data.get("version") != expected_version:
    raise SystemExit("native binary version does not match the release version")
if data.get("commit") != expected_commit:
    raise SystemExit("native binary commit does not match the release commit")
if data.get("go_version") != expected_go:
    raise SystemExit("native binary Go version does not match the toolchain")
' "$version" "$commit" "$go_version"
  fi

  binary_sha256="$(sha256sum "$binary" | cut -d ' ' -f 1)"
  manifest="$work/manifest.json"
  python3 -c '
import json
import sys

manifest = {
    "format": "portemon-release-v1",
    "commit": sys.argv[1],
    "version": sys.argv[2],
    "go_version": sys.argv[3],
    "goos": "linux",
    "goarch": sys.argv[4],
    "binary_sha256": sys.argv[5],
}
with open(sys.argv[6], "w", encoding="utf-8") as handle:
    json.dump(manifest, handle, indent=2)
    handle.write("\n")
' "$commit" "$version" "$go_version" "$arch" "$binary_sha256" "$manifest"

  chmod 0755 "$binary"
  chmod 0644 "$manifest"
  touch -d "@$source_date_epoch" "$binary" "$manifest"

  archive_name="portemon-server_${version}_linux_${arch}.tar.gz"
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$source_date_epoch" \
    -cf "$staging/$archive_name.tar" -C "$work" portemon-server manifest.json
  gzip -n -c "$staging/$archive_name.tar" >"$staging/$archive_name"
  rm -f "$staging/$archive_name.tar"
  cp "$manifest" "$staging/portemon-server_${version}_linux_${arch}.manifest.json"
done

# Publish only after both architectures succeeded.
mkdir -p "$dist_dir"
for artifact in "$staging"/portemon-server_*.tar.gz "$staging"/portemon-server_*.manifest.json; do
  name="$(basename "$artifact")"
  rm -f "$dist_dir/$name"
  cp "$artifact" "$dist_dir/$name"
  chmod 0644 "$dist_dir/$name"
done

printf 'release artifacts written to dist/\n'
ls -1 "$dist_dir"/portemon-server_"$version"_linux_*.tar.gz \
  "$dist_dir"/portemon-server_"$version"_linux_*.manifest.json
