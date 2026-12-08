#!/usr/bin/env bash
# Tests scripts/check-scheduled-workflows.sh: a scheduled workflow without a
# pull_request trigger, or with a failure-alert job that a pull request can
# set off, is rejected; a guarded one, an upload step on failure, and an
# unscheduled workflow pass.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-scheduled-workflows.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
case_dir() { rm -rf "$tmp/w"; mkdir -p "$tmp/w"; cat > "$tmp/w/x.yml"; }
pass() { "$script" "$tmp/w" 2>/dev/null || { echo "check-scheduled-workflows: rejected $1" >&2; exit 1; }; }
fail() { if "$script" "$tmp/w" 2>/dev/null; then echo "check-scheduled-workflows: accepted $1" >&2; exit 1; fi; }

case_dir <<'Y'
on:
  schedule:
    - cron: '0 1 * * *'
  workflow_dispatch:
jobs:
  a: { runs-on: x }
Y
fail "a schedule without pull_request"

case_dir <<'Y'
on:
  schedule:
    - cron: '0 1 * * *'
  pull_request:
    paths: [x]
jobs:
  report:
    if: failure()
Y
fail "an alert a pull request can trigger"

case_dir <<'Y'
on:
  schedule:
    - cron: '0 1 * * *'
  pull_request:
    paths: [x]
jobs:
  report:
    if: failure() && github.event_name == 'schedule'
    steps:
      - if: failure()
        run: echo upload
Y
pass "a step that uploads on failure (not an alert)"

case_dir <<'Y'
on:
  schedule:
    - cron: '0 1 * * *'
  pull_request:
    paths: [x]
jobs:
  report:
    if: failure() && github.event_name == 'schedule'
Y
pass "a guarded scheduled workflow"

case_dir <<'Y'
on:
  push:
jobs:
  a:
    steps:
      - if: failure()
Y
pass "an unscheduled workflow"
echo "check-scheduled-workflows: ok"
