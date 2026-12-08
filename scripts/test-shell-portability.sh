#!/usr/bin/env bash
# Scripts run on macOS's bash 3.2 as well as CI's bash 5. Some constructs are
# correct in both but unusable in 3.2: a pattern substitution with a
# character class over a large string (${var//[[:space:]]/}) is quadratic
# there and spun for minutes on a release's changelog section. Use grep or
# tr on such strings instead.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if bad="$(cd "$root" && git grep -nE '\$\{[A-Za-z_][A-Za-z0-9_]*//\[\[:' -- '*.sh' '.github/**' ':!scripts/test-shell-portability.sh' | grep -vE '^[^:]+:[0-9]+:\s*#')"; then
  echo "test-shell-portability: character-class substitution over a string is quadratic in bash 3.2; use grep or tr:" >&2
  echo "$bad" >&2
  exit 1
fi
echo "test-shell-portability: ok"
