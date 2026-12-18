#!/usr/bin/env bash
# Tests scripts/check-release-branch.sh in a throwaway repository: a release
# branch passes with VERSION, a changelog section and the README naming the
# new version as the latest release, and fails when the README still names
# the previous release, when VERSION does not match the branch, or when the
# branch is not a release or hotfix branch.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
repo="$tmp/r"
git init -q "$repo"
mkdir -p "$repo/scripts"
cp "$here/check-release-branch.sh" "$here/changelog-section.sh" "$repo/scripts/"
cat >"$repo/CHANGELOG.md" <<'M'
# Changelog

## [Unreleased]

## [0.2.0] - 2026-02-01

### Added

- Something new.

## [0.1.0] - 2026-01-01

### Added

- First release.
M
echo "0.2.0" >"$repo/VERSION"
echo "Latest release: [v0.1.0](https://example.test/v0.1.0)." >"$repo/README.md"
git -C "$repo" add -A
git -C "$repo" -c user.name=t -c user.email=t@example.test commit -qm base
git -C "$repo" tag v0.1.0

check() { (cd "$repo" && scripts/check-release-branch.sh "$1") >"$tmp/out" 2>&1; }
fail() { echo "check-release-branch: $1" >&2; cat "$tmp/out" >&2; exit 1; }

if check release/0.2.0; then fail "a README still naming the previous release passed"; fi
grep -q "update the documents before the release" "$tmp/out" || fail "the README refusal does not say what to do"

echo "Latest release: [v0.2.0](https://example.test/v0.2.0)." >"$repo/README.md"
check release/0.2.0 || fail "a complete release branch failed"
check hotfix/0.2.0 || fail "a complete hotfix branch failed"

if check release/0.3.0; then fail "a VERSION that does not match the branch passed"; fi
if check feature/x; then fail "a feature branch into main passed"; fi
echo "check-release-branch: ok"
