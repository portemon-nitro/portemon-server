#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

MODE=full
case "${1:-}" in
"") ;;
--static) MODE=static ;;
*)
  printf 'usage: scripts/check.sh [--static]\n' >&2; exit 2
  ;;
esac
if [ "$#" -gt 1 ]; then
  printf 'usage: scripts/check.sh [--static]\n' >&2
  exit 2
fi

cd "$ROOT"
require_tools actionlint shellcheck gitleaks

SHELL_FILES=(
  scripts/bootstrap.sh
  scripts/check.sh
  scripts/lib.sh
  scripts/check-infra.sh
  scripts/check-ops.sh
  scripts/build-release.sh
  scripts/image-smoke.sh
  scripts/backup.sh
  scripts/restore.sh
  scripts/hooks/pre-commit
  tests/ops/backup_test.sh
)

step "module tidiness and verification"
go mod tidy -diff
go mod verify

step "go vet"
go vet ./...

step "gofmt/gofumpt check (non-mutating)"
go_fmt_diff="$(go tool gofumpt -l cmd internal)"
if [ -n "$go_fmt_diff" ]; then
  printf '%s\n' "$go_fmt_diff"
  fail "Go sources are not gofumpt-formatted (run mise run fmt)"
fi
goimports_diff="$(go tool goimports -local github.com/portemon-nitro/portemon-server -l cmd internal)"
if [ -n "$goimports_diff" ]; then
  printf '%s\n' "$goimports_diff"
  fail "Go sources are not goimports-formatted (run mise run fmt)"
fi

step "staticcheck"
go tool staticcheck ./...

step "errcheck"
go tool errcheck ./...

step "actionlint"
actionlint

step "shellcheck"
shellcheck -x "${SHELL_FILES[@]}"

step "shfmt check"
shfmt_diff="$(go tool shfmt -i 2 -d "${SHELL_FILES[@]}")"
if [ -n "$shfmt_diff" ]; then
  printf '%s\n' "$shfmt_diff"
  fail "shell scripts are not shfmt-formatted (run mise run fmt)"
fi

step "gitleaks (redacted)"
gitleaks dir . --config .gitleaks.toml --redact --no-banner

if [ "$MODE" = "static" ]; then
  printf '\nstatic checks passed\n'
  exit 0
fi

step "tests (race, shuffled)"
# Race tests need a C compiler for cgo. mise provides it
# (zig in [tools], CC="zig cc" in [env], loaded above via
# lib.sh); fail clearly instead of falling back to an
# ambient toolchain when it is missing.
cc_tool="${CC:-cc}"
cc_tool="${cc_tool%% *}"
require_command "$cc_tool"
go test -race -shuffle=on -count=1 ./...

step "linux amd64/arm64 builds"
mkdir -p "$ROOT/.cache/build-check"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$ROOT/.cache/build-check/portemon-server-linux-amd64" ./cmd/portemon-server
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$ROOT/.cache/build-check/portemon-server-linux-arm64" ./cmd/portemon-server

step "govulncheck"
go tool govulncheck ./...

step "bounded fuzzing"
go test -run='^$' -fuzz='^FuzzDecodeEnvelope$' -fuzztime=10s ./internal/server/
go test -run='^$' -fuzz='^FuzzSaveUploadEnvelope$' -fuzztime=10s ./internal/server/
go test -run='^$' -fuzz='^FuzzTradeOfferEnvelope$' -fuzztime=10s ./internal/server/
go test -run='^$' -fuzz='^FuzzTradePartyEnvelope$' -fuzztime=10s ./internal/server/
go test -run='^$' -fuzz='^FuzzTradeManifest$' -fuzztime=10s ./internal/server/

step "infrastructure checks (terraform, tflint, mock plan)"
require_tools terraform tflint
"$SCRIPT_DIR/check-infra.sh"

step "operational checks (backup behavior; image smoke runs in the release workflow)"
"$SCRIPT_DIR/check-ops.sh"

printf '\nall checks passed\n'
