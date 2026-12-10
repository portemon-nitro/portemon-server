#!/usr/bin/env bash
set -euo pipefail

# Local operating-script checks: shell syntax/static analysis over
# every shell file in the operational surface, plus the isolated
# backup behavior test. No root, real mount, block device,
# network, or production host is required. (The container image
# smoke test runs in the release workflow, where a container
# runtime is guaranteed.)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

require_tools shellcheck python3 tar sha256sum restic timeout

cd "$ROOT"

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

step "shellcheck (operational scripts)"
shellcheck -x "${SHELL_FILES[@]}"

step "shfmt check (operational scripts)"
shfmt_diff="$(go tool shfmt -i 2 -d "${SHELL_FILES[@]}")"
if [ -n "$shfmt_diff" ]; then
  printf '%s\n' "$shfmt_diff"
  fail "shell scripts are not shfmt-formatted (run mise run fmt)"
fi

step "backup workflow behavior (local restic repositories)"
bash tests/ops/backup_test.sh

printf '\noperational checks passed\n'
