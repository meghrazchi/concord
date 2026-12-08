#!/usr/bin/env bash
# Tests scripts/check-workflow-timeouts.sh: a job without timeout-minutes, or
# with one above the maximum or not a number, is rejected; bounded jobs and
# jobs that call a reusable workflow pass.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-workflow-timeouts.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
case_dir() { rm -rf "$tmp/w"; mkdir -p "$tmp/w"; cat > "$tmp/w/x.yml"; }
pass() { "$script" "$tmp/w" 2>/dev/null || { echo "check-workflow-timeouts: rejected $1" >&2; exit 1; }; }
fail() { if "$script" "$tmp/w" 2>/dev/null; then echo "check-workflow-timeouts: accepted $1" >&2; exit 1; fi; }

case_dir <<'Y'
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    timeout-minutes: 10
    steps: [{ run: 'true' }]
  b:
    runs-on: ubuntu-latest
    steps: [{ run: 'true' }]
Y
fail "a job without timeout-minutes after a bounded one"

case_dir <<'Y'
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    steps: [{ run: 'true' }]
permissions: {}
Y
fail "an unbounded last job followed by another top-level key"

case_dir <<'Y'
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    timeout-minutes: 600
    steps: [{ run: 'true' }]
Y
fail "a timeout above the maximum"

case_dir <<'Y'
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    timeout-minutes: ${{ inputs.t }}
    steps: [{ run: 'true' }]
Y
fail "a timeout that is not a number"

case_dir <<'Y'
on: push
jobs:
  a:
    runs-on: ubuntu-latest
    timeout-minutes: 15 # a comment
    steps:
      - run: 'true'
        timeout-minutes: 5
  deploy:
    needs: a
    uses: ./.github/workflows/deploy.yml
Y
pass "bounded jobs and a reusable-workflow call"
echo "check-workflow-timeouts: ok"
