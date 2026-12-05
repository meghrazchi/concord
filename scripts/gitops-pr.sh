#!/usr/bin/env bash
# Commit the digest bump on a branch and open (optionally auto-merge) a PR.
# Usage: scripts/gitops-pr.sh <dev|staging|prod> <vX.Y.Z> [automerge:0|1]
# Requires: git and an authenticated gh. Run scripts/gitops-bump.sh first.
set -euo pipefail

if [[ $# -lt 2 || $# -gt 3 ]]; then
  echo "usage: $0 <dev|staging|prod> <vX.Y.Z> [0|1]" >&2
  exit 2
fi
env_name="$1"; version="$2"; automerge="${3:-0}"
[[ "$env_name" =~ ^(dev|staging|prod)$ ]] || { echo "gitops-pr: ENV must be dev, staging or prod" >&2; exit 2; }
[[ "$version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || { echo "gitops-pr: VERSION must look like v1.2.3" >&2; exit 2; }
[[ -z "$automerge" || "$automerge" =~ ^[01]$ ]] || { echo "gitops-pr: AUTOMERGE must be 0 or 1" >&2; exit 2; }

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
path="deploy/gitops/envs/$env_name"
[[ -d "$path" ]] || { echo "gitops-pr: not configured: $path does not exist" >&2; exit 3; }
command -v gh >/dev/null 2>&1 || { echo "gitops-pr: gh is required" >&2; exit 1; }

if [[ -z "$(git status --porcelain -- "$path")" ]]; then
  echo "gitops-pr: no changes under $path, nothing to do"
  exit 0
fi

branch="chore/gitops-${env_name}-${version}"
base="${GITOPS_BASE_BRANCH:-main}"
# CI-only script: it moves the checkout to the bump branch and restores the
# original ref on exit so a local caller is not left stranded.
orig_ref="$(git symbolic-ref --quiet --short HEAD || git rev-parse HEAD)"
trap 'git checkout --quiet "$orig_ref" || true' EXIT
git checkout -B "$branch"
git add -- "$path"
git commit -m "chore(gitops): bump ${env_name} to ${version}"
git push --force-with-lease origin "$branch"

url="$(gh pr list --head "$branch" --json url --jq '.[0].url' 2>/dev/null || true)"
if [[ -z "$url" ]]; then
  url="$(gh pr create --base "$base" --head "$branch" \
    --title "chore(gitops): bump ${env_name} to ${version}" \
    --body "Automated image digest bump for ${env_name} (${version}). Digests were verified by make verify-images.")"
fi
echo "$url"
if [[ "$automerge" == "1" ]]; then
  gh pr merge "$url" --auto --squash
fi
