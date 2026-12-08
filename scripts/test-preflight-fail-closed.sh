#!/usr/bin/env bash
# Preflight steps fail closed: a check whose tool is missing fails, it is
# never skipped. A condition like `if touches ... && command -v helm` turns
# the whole step off on a machine without the tool and lets the push pass.
# Tools are run through scripts/hooks/tool.sh (which installs the pinned
# version) or checked inside the step, which then fails.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if bad="$(grep -nE '^\s*(if|elif)\b.*(command -v|which |type -p|hash )' "$root/scripts/preflight.sh")"; then
  echo "test-preflight-fail-closed: a preflight step is skipped when a tool is missing; fail inside the step instead:" >&2
  echo "$bad" >&2
  exit 1
fi
echo "test-preflight-fail-closed: ok"
