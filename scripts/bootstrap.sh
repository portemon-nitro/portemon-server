#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/lib.sh
. "$SCRIPT_DIR/lib.sh"

if ! command -v mise >/dev/null 2>&1; then
  fail "mise is required: install it from https://mise.jdx.dev/getting-started.html, then run mise run bootstrap"
fi

printf 'installing pinned tools with mise (shared cache)\n'
(cd "$ROOT" && mise install)
eval "$(cd "$ROOT" && mise env -s bash)"

require_tools actionlint shellcheck gitleaks terraform tflint caddy restic zig

# Pre-commit hook: only configure when unset or already pointing here.
if git -C "$ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  current="$(git -C "$ROOT" config --get core.hooksPath || true)"
  if [ -z "$current" ]; then
    git -C "$ROOT" config core.hooksPath scripts/hooks
    printf 'installed pre-commit hook via core.hooksPath=scripts/hooks\n'
  elif [ "$current" = "scripts/hooks" ]; then
    printf 'pre-commit hook already configured\n'
  else
    printf 'core.hooksPath is %s; left unchanged. To opt in run:\n  git config core.hooksPath scripts/hooks\n' "$current"
  fi
fi

printf '\nbootstrap complete\n'
