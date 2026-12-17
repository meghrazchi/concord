#!/usr/bin/env bash
# Fails when a workflow, the Makefile, the coverage configuration or a compose
# file names a path of this repository that does not exist (a script, a test
# directory, a compose overlay, a package to gate). Such a reference fails
# only when that step finally runs, often long after the file moved
# (test/load/*.js and deploy/compose/compose.e2e.yaml were referenced for
# months while CI kept those jobs switched off). Globs must match at least
# one file.
# Paths a step creates while it runs, or that are reserved for a component
# not built yet, are listed in scripts/referenced-paths-allowlist.txt with a
# reason; an entry that no longer matches a missing reference fails, so the
# list only shrinks.
# Usage: scripts/check-referenced-paths.sh [root]
set -euo pipefail
root="${1:-$(git rev-parse --show-toplevel)}"
cd "$root"
allow="scripts/referenced-paths-allowlist.txt"
found="$(mktemp)"; trap 'rm -f "$found"' EXIT
sources=(Makefile .testcoverage.yml .github/workflows/*.yml deploy/compose/*.yaml)
prefixes='scripts|deploy|test|internal|cmd|proto|pkg|web|web-staff'
status=0
for src in "${sources[@]}"; do
  [[ -e "$src" ]] || continue
  # Repository-relative paths: a known top-level directory, then path
  # characters; ./ and quotes are stripped. Lines that are comments are
  # skipped, and so are template expressions (${{ }}, $(...), $var).
  { grep -nE "(^|[^A-Za-z0-9_./-])(\./)?($prefixes)/[A-Za-z0-9_.*/-]+" "$src" || true; } | { grep -vE '^[0-9]+:[[:space:]]*#' || true; } |
  while IFS=: read -r line text; do
    { grep -oE "(^|[^A-Za-z0-9_./\$-])(\./)?($prefixes)/[A-Za-z0-9_.*/-]+" <<<"$text" || true; } | sed -E 's#^[^a-z.]##; s#^\./##; s#[.,]+$##' |
    while IFS= read -r p; do
      [[ "$p" == */ ]] && p="${p%/}"
      [[ "$p" == *...* ]] && p="${p%%...*}" && p="${p%/}"   # Go ./x/... patterns
      [[ -n "$p" ]] || continue
      [[ "$p" == *'.*'* ]] && continue   # a regular expression (.testcoverage.yml), not a path
      if [[ "$p" == *'*'* ]]; then
        # One level with the shell; ** with Git's glob pathspec (bash 3.2 has
        # no globstar).
        compgen -G "$p" >/dev/null && continue
        [[ -n "$(git ls-files -- ":(glob)$p" | head -n1)" ]] && continue
      elif [[ -e "$p" ]]; then
        continue
      fi
      echo "$p	$src:$line"
    done
  done
done | sort -u >"$found"
# allowed <path>: listed in the allowlist (first field).
allowed() { [[ -e "$allow" ]] && grep -v '^#' "$allow" | awk '{print $1}' | grep -qxF "$1"; }
while IFS=$'\t' read -r p where; do
  [[ -n "$p" ]] || continue
  allowed "$p" && continue
  echo "$where: names $p, which does not exist" >&2; status=1
done <"$found"
if [[ -e "$allow" ]]; then
  while read -r p reason; do
    [[ -z "$p" || "$p" == \#* ]] && continue
    [[ -n "$reason" ]] || { echo "$allow: $p has no reason" >&2; status=1; }
    cut -f1 "$found" | grep -qxF "$p" || { echo "$allow: $p is no longer needed (it exists, or nothing names it); remove the line" >&2; status=1; }
  done <"$allow"
fi
exit "$status"
