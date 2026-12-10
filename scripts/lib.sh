# shellcheck shell=bash
# Shared environment for repository scripts. Sourced, not executed.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# Put mise-managed tools on PATH when they are installed. Failures are
# silent here: bootstrap is responsible for installing and reporting.
if command -v mise >/dev/null 2>&1; then
  if mise_env="$(cd "$ROOT" && mise env -s bash 2>/dev/null)"; then
    eval "$mise_env"
  fi
fi

fail() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_command() {
  local name="$1"
  command -v "$name" >/dev/null 2>&1 || fail "missing required command: $name (run mise run bootstrap)"
}

require_tools() {
  local tool
  for tool in "$@"; do
    require_command "$tool"
  done
}

step() {
  printf '\n==> %s\n' "$*"
}
