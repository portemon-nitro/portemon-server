#!/usr/bin/env bash
set -euo pipefail

# Credential-free infrastructure checks: Terraform formatting,
# backend-disabled initialization against the committed lockfiles,
# validation, lint, and mock-provider plan tests for every root,
# plus rendered Caddy configuration validation. No cloud account,
# hostname, or secret is required.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

require_tools terraform tflint caddy python3

cd "$ROOT"

for root in infra/bootstrap infra/oci infra/backblaze; do
  step "terraform fmt ($root)"
  terraform -chdir="$root" fmt -check -diff

  step "terraform init, backend disabled, lockfile readonly ($root)"
  terraform -chdir="$root" init -backend=false -input=false -lockfile=readonly

  step "terraform validate ($root)"
  terraform -chdir="$root" validate

  step "tflint ($root)"
  (cd "$root" && tflint --minimum-failure-severity=warning)
done

step "terraform mock-provider tests (infra/oci)"
terraform -chdir=infra/oci test

step "terraform mock-provider tests (infra/backblaze)"
terraform -chdir=infra/backblaze test

step "caddy template validation"
caddy_tmp="$(mktemp -d)"
trap 'rm -rf "$caddy_tmp"' EXIT
sed 's/__HOSTNAME__/service.example.invalid/' deploy/Caddyfile.tmpl >"$caddy_tmp/Caddyfile"
env HOME="$caddy_tmp" XDG_DATA_HOME="$caddy_tmp/data" XDG_CONFIG_HOME="$caddy_tmp/config" \
  caddy validate --config "$caddy_tmp/Caddyfile" --adapter caddyfile
printf '{\n\tadmin 127.0.0.1:2019\n}\n' >"$caddy_tmp/Caddyfile.disabled"
env HOME="$caddy_tmp" XDG_DATA_HOME="$caddy_tmp/data" XDG_CONFIG_HOME="$caddy_tmp/config" \
  caddy validate --config "$caddy_tmp/Caddyfile.disabled" --adapter caddyfile

printf '\ninfrastructure checks passed\n'
