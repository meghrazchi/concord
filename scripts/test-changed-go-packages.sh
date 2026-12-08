#!/usr/bin/env bash
# Tests scripts/changed-go-packages.sh in a throwaway module: a changed
# package with default-build files is listed, a changed package whose files
# all need a build tag is not, and an unchanged package is not.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/changed-go-packages.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
g() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=main "$@"; }
cd "$tmp"
g init -q
printf 'module example.test/m\n\ngo 1.22\n' > go.mod
mkdir -p plain tagged untouched
printf 'package plain\n' > plain/a.go
printf '//go:build integration\n\npackage tagged\n' > tagged/a.go
printf 'package untouched\n' > untouched/a.go
g add -A && g commit -q -m base
printf 'package plain\n\nconst X = 1\n' > plain/a.go
printf '//go:build integration\n\npackage tagged\n\nconst X = 1\n' > tagged/a.go
g commit -q -am change
got="$(GOFLAGS=-mod=mod "$script" HEAD~1)"
[[ "$got" == "example.test/m/plain" ]] || { echo "changed-go-packages: got '$got', want 'example.test/m/plain'" >&2; exit 1; }
echo "changed-go-packages: ok"
