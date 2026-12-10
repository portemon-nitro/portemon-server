#!/usr/bin/env bash
set -euo pipefail

# Credential-free infrastructure checks: Terraform formatting,
# backend-disabled initialization against the committed lockfiles,
# validation, lint, and mock-provider tests for the one remaining
# infrastructure root (the independent Backblaze bucket). Host
# provisioning, proxy, and networking are owned by the personal
# infrastructure repository and are not checked here. No cloud
# account or secret is required.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

require_tools terraform tflint python3

cd "$ROOT"

root="infra/backblaze"
step "terraform fmt ($root)"
terraform -chdir="$root" fmt -check -diff

step "terraform init, backend disabled, lockfile readonly ($root)"
terraform -chdir="$root" init -backend=false -input=false -lockfile=readonly

step "terraform validate ($root)"
terraform -chdir="$root" validate

step "tflint ($root)"
(cd "$root" && tflint --minimum-failure-severity=warning)

step "terraform mock-provider tests (infra/backblaze)"
terraform -chdir=infra/backblaze test

printf '\ninfrastructure checks passed\n'
