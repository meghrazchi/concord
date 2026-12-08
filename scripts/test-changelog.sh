#!/usr/bin/env bash
# Tests scripts/check-changelog.sh and scripts/changelog-release.sh in a
# throwaway repository: bad fragments and new [Unreleased] lines are
# rejected; a release merges old [Unreleased] entries and fragments by
# section, leaves an empty [Unreleased], deletes the fragments, and keeps
# older versions untouched.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
repo="$tmp/r"
git init -q "$repo"
mkdir -p "$repo/scripts" "$repo/changelog.d"
cp "$here/check-changelog.sh" "$here/changelog-release.sh" "$repo/scripts/"
cat >"$repo/CHANGELOG.md" <<'M'
# Changelog

## [Unreleased]

### Fixed

- An old fix.

## [0.1.0] - 2026-01-01

### Added

- First release.
M
git -C "$repo" add -A
git -C "$repo" -c user.name=t -c user.email=t@example.test commit -qm base
git -C "$repo" branch -q base
check() { "$repo/scripts/check-changelog.sh" "$repo" base 2>/dev/null; }
die() { echo "changelog: $1" >&2; exit 1; }

check || die "rejected the base tree"
"$repo/scripts/check-changelog.sh" "$repo" no-such-ref 2>/dev/null && die "passed without its base"
printf -- '- New thing.\n' >"$repo/changelog.d/new-thing.added.md"
check || die "rejected a good fragment"
printf -- '- New thing.\n' >"$repo/changelog.d/New_Thing.added.md"
check && die "accepted a badly named fragment"
rm "$repo/changelog.d/New_Thing.added.md"
printf -- '- x\n' >"$repo/changelog.d/thing.improved.md"
check && die "accepted an unknown section"
rm "$repo/changelog.d/thing.improved.md"
printf '\n\n' >"$repo/changelog.d/empty.fixed.md"
check && die "accepted an empty fragment"
printf '### Added\n- x\n' >"$repo/changelog.d/empty.fixed.md"
check && die "accepted a fragment with a heading"
rm "$repo/changelog.d/empty.fixed.md"
cp "$repo/CHANGELOG.md" "$tmp/keep"
awk '{print} /^- An old fix\.$/ {print "- A direct edit."}' "$tmp/keep" >"$repo/CHANGELOG.md"
check && die "accepted a new line under [Unreleased]"
cp "$tmp/keep" "$repo/CHANGELOG.md"

printf -- '- Fixed a bug.\n' >"$repo/changelog.d/bug.fixed.md"
printf -- '- Tightened TLS.\n' >"$repo/changelog.d/tls.security.md"
"$repo/scripts/changelog-release.sh" 0.2.0 2026-02-02 "$repo" >/dev/null
want='# Changelog

## [Unreleased]

## [0.2.0] - 2026-02-02

### Added

- New thing.

### Fixed

- An old fix.
- Fixed a bug.

### Security

- Tightened TLS.

## [0.1.0] - 2026-01-01

### Added

- First release.'
[[ "$(cat "$repo/CHANGELOG.md")" == "$want" ]] || { diff <(echo "$want") "$repo/CHANGELOG.md" >&2; die "release section is wrong"; }
[[ -z "$(find "$repo/changelog.d" -name '*.md')" ]] || die "fragments were not deleted"
check || die "rejected the released changelog"
"$repo/scripts/changelog-release.sh" 0.2.0 2026-02-03 "$repo" >/dev/null 2>&1 && die "released the same version twice"
"$repo/scripts/changelog-release.sh" 0.3.0 2026-02-03 "$repo" >/dev/null 2>&1 && die "released with nothing to release"
echo "changelog: ok"
