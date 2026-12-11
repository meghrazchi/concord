#!/usr/bin/env bash
# Refuses a commit message that lists anyone or anything besides its author
# as a contributor: no Co-authored-by trailer (an AI model, agent, bot or
# tool, or anyone else), and no "Generated with/by" line. The repository's
# only contributor is its owner; tools that help are not credited.
# Usage: scripts/check-no-attribution.sh <message file>   (commit-msg hook)
#        git log --format=%B <range> | scripts/check-no-attribution.sh -
set -euo pipefail
input="${1:?usage: $0 <message file | ->}"
pattern='^[[:space:]]*co-authored-by:|^[[:space:]]*(🤖[[:space:]]*)?generated (with|by)[[:space:]]'
if [[ "$input" == "-" ]]; then found="$(grep -Ein "$pattern" || true)"
else found="$(grep -Ein "$pattern" "$input" || true)"; fi
if [[ -n "$found" ]]; then
  echo "commit message credits a contributor other than its author (no agents, tools or co-authors):" >&2
  echo "$found" >&2
  exit 1
fi
