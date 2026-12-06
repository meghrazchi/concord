#!/usr/bin/env bash
# Prints the Go packages (import paths, space separated) that changed
# between BASE and the working tree and have files in the default build.
# A package whose files all carry a build tag (integration helpers such as
# pgtest) is left out: naming it fails `go test` without that tag.
# Shared by preflight and CI so both stress and fuzz the same set.
# Usage: scripts/changed-go-packages.sh <base-ref>
set -euo pipefail
base="${1:?usage: $0 <base-ref>}"
dirs="$( { git diff --name-only "$base"...HEAD -- '*.go'; git diff --name-only HEAD -- '*.go'; } |
  xargs -r -n1 dirname | sort -u | while read -r d; do [[ -d "$d" ]] && echo "./$d"; done || true)"
[[ -z "$dirs" ]] && exit 0
# shellcheck disable=SC2086 # one word per directory
go list -e -f '{{if or .GoFiles .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' $dirs | tr '\n' ' ' | sed 's/ *$//'
