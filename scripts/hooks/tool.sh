#!/usr/bin/env bash
# Runs a check tool the same way on every machine: the binary on PATH when
# installed, otherwise the pinned version CI uses: built with Go when the tool
# is written in Go, so a broken or missing Docker never disables a check;
# Docker or npx otherwise.
# Usage: scripts/hooks/tool.sh <golangci-lint|gitleaks|markdownlint|actionlint|kyverno|shellcheck> [args...]
set -euo pipefail
root="$(git rev-parse --show-toplevel)"
tool="$1"; shift

case "$tool" in
  golangci-lint)
    bin="$(command -v golangci-lint || true)"
    [[ -z "$bin" && -x "$(go env GOPATH)/bin/golangci-lint" ]] && bin="$(go env GOPATH)/bin/golangci-lint"
    [[ -n "$bin" ]] || { echo "golangci-lint is missing: make setup" >&2; exit 1; }
    exec "$bin" "$@" ;;
  gitleaks)
    # Built natively at the version CI pins, so the hook needs no Docker.
    if command -v gitleaks >/dev/null; then exec gitleaks "$@"; fi
    exec go run "github.com/zricethezav/gitleaks/v8@${GITLEAKS_VERSION:-v8.30.1}" "$@" ;;
  markdownlint)
    if command -v markdownlint-cli2 >/dev/null; then exec markdownlint-cli2 "$@"; fi
    exec npx --yes markdownlint-cli2@0.24.2 "$@" ;;
  actionlint)
    exec go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 "$@" ;;
  kyverno)
    if command -v kyverno >/dev/null; then exec kyverno "$@"; fi
    exec docker run --rm -v "$root:/repo" -w /repo ghcr.io/kyverno/kyverno-cli:v1.20.0 "$@" ;;
  shellcheck)
    if command -v shellcheck >/dev/null; then exec shellcheck "$@"; fi
    exec docker run --rm -v "$root:/repo" -w /repo koalaman/shellcheck:v0.11.0 "$@" ;;
  *)
    echo "unknown tool: $tool" >&2; exit 2 ;;
esac
