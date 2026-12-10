#!/usr/bin/env bash
set -euo pipefail

# Local operating-script checks: shell syntax/static analysis over
# every shell file in the operational surface, plus the isolated
# mount-guard and deployment failure-path behavior tests. No root,
# real mount, block device, network, or production host is required.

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
  scripts/deploy.sh
  scripts/require-data-volume.sh
  scripts/initialize-data-volume.sh
  scripts/backup.sh
  scripts/restore.sh
  scripts/hooks/pre-commit
  deploy/remote-deploy.sh
  tests/ops/volume_test.sh
  tests/ops/deploy_test.sh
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

step "data volume guard behavior"
bash tests/ops/volume_test.sh

step "deploy failure-path behavior"
bash tests/ops/deploy_test.sh

step "backup workflow behavior (local restic repositories)"
bash tests/ops/backup_test.sh

printf '\noperational checks passed\n'
