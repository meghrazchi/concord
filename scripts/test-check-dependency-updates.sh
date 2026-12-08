#!/usr/bin/env bash
# Tests scripts/check-dependency-updates.sh in a throwaway repository: a
# go.mod, package.json or OpenTofu lock file in a directory dependabot.yml
# does not list is rejected, as are workflows without github-actions; a
# fully listed repository passes, and untracked files are ignored.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-dependency-updates.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
repo="$tmp/r"
git init -q "$repo"
mkdir -p "$repo/.github/workflows" "$repo/tools" "$repo/web" "$repo/infra/prod"
touch "$repo/go.mod" "$repo/tools/go.mod" "$repo/web/package.json" "$repo/infra/prod/.terraform.lock.hcl" "$repo/.github/workflows/ci.yml"
git -C "$repo" add -A
config() { cat > "$repo/.github/dependabot.yml"; }
pass() { "$script" "$repo" 2>/dev/null || { echo "check-dependency-updates: rejected $1" >&2; exit 1; }; }
fail() { if "$script" "$repo" 2>/dev/null; then echo "check-dependency-updates: accepted $1" >&2; exit 1; fi; }

config <<'Y'
version: 2
updates:
  - package-ecosystem: gomod
    directories: ["/", "/tools"]
  - package-ecosystem: npm
    directory: "/web"
  - package-ecosystem: opentofu
    directories: ["/infra/prod"]
  - package-ecosystem: github-actions
    directory: "/"
Y
pass "every manifest listed"

mkdir -p "$repo/untracked"; touch "$repo/untracked/go.mod"
pass "an untracked go.mod"

config <<'Y'
version: 2
updates:
  - package-ecosystem: gomod
    directories: ["/"]
  - package-ecosystem: npm
    directory: "/web"
  - package-ecosystem: opentofu
    directories: ["/infra/prod"]
  - package-ecosystem: github-actions
    directory: "/"
Y
fail "a nested go.mod that is not listed"

config <<'Y'
version: 2
updates:
  - package-ecosystem: gomod
    directories: ["/", "/tools", "/web"]
  - package-ecosystem: opentofu
    directories: ["/infra/prod"]
  - package-ecosystem: github-actions
    directory: "/"
Y
fail "a package.json listed only under another ecosystem"

config <<'Y'
version: 2
updates:
  - package-ecosystem: gomod
    directories: ["/", "/tools"]
  - package-ecosystem: npm
    directory: "/web"
  - package-ecosystem: opentofu
    directories: ["/infra/prod"]
Y
fail "workflows without github-actions"

rm "$repo/.github/dependabot.yml"
fail "a missing dependabot.yml"
echo "check-dependency-updates: ok"
