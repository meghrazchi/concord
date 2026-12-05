#!/usr/bin/env bash
# Runs a check tool the same way on every machine: the binary on PATH when
# installed, otherwise the pinned version CI uses: built with Go when the tool
# is written in Go, so a broken or missing Docker never disables a check;
# Docker or npx otherwise.
# Usage: scripts/hooks/tool.sh <golangci-lint|gitleaks|markdownlint|actionlint|kyverno|shellcheck|squawk> [args...]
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
  squawk)
    # PostgreSQL migration linter (CI: sbdchd/squawk-action).
    if command -v squawk >/dev/null; then exec squawk "$@"; fi
    exec npx --yes squawk-cli@2.74.0 "$@" ;;
  actionlint)
    exec go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 "$@" ;;
  kyverno)
    # Pinned release binary (same version as CI), verified and cached.
    if command -v kyverno >/dev/null; then exec kyverno "$@"; fi
    v=v1.20.0
    case "$(uname -s).$(uname -m)" in
      Darwin.arm64)  arch=darwin_arm64  sum=9f7e537bdf39ff4f1819d978aec791a4dafa1cfd382f75f53baf422702452149 ;;
      Darwin.x86_64) arch=darwin_x86_64 sum=2e31ed3df7fda3252a74c897eb6b7b581e634e0759796b43ce0d2472d7376275 ;;
      Linux.aarch64) arch=linux_arm64   sum=7d002205369f8ebb8a5570efb6a1bfc4fa02e67ca74d6d8cf2f27783e0e54759 ;;
      Linux.x86_64)  arch=linux_x86_64  sum=06b8f3ca7b5626473be8fb4d343ad54ab84e317142766f72420e7d44b80942e2 ;;
      *) exec docker run --rm -v "$root:/repo" -w /repo "ghcr.io/kyverno/kyverno-cli:$v" "$@" ;;
    esac
    cache="${XDG_CACHE_HOME:-$HOME/.cache}/concord-tools/kyverno-$v"
    if [[ ! -x "$cache/kyverno" ]]; then
      tmp="$(mktemp -d)"
      curl -fsSLo "$tmp/k.tgz" "https://github.com/kyverno/kyverno/releases/download/$v/kyverno-cli_${v}_$arch.tar.gz"
      echo "$sum  $tmp/k.tgz" | shasum -a 256 -c - >/dev/null
      tar -xzf "$tmp/k.tgz" -C "$tmp" kyverno
      mkdir -p "$cache" && mv "$tmp/kyverno" "$cache/kyverno"
      rm -rf "$tmp"
    fi
    exec "$cache/kyverno" "$@" ;;
  shellcheck)
    # Pinned release binary, verified by SHA-256 and cached per user.
    if command -v shellcheck >/dev/null; then exec shellcheck "$@"; fi
    v=v0.11.0
    case "$(uname -s).$(uname -m)" in
      Darwin.arm64)  arch=darwin.aarch64 sum=339b930feb1ea764467013cc1f72d09cd6b869ebf1013296ba9055ab2ffbd26f ;;
      Darwin.x86_64) arch=darwin.x86_64  sum=c2c15e08df0e8fbc374c335b230a7ee958c313fa5714817a59aa59f1aa594f51 ;;
      Linux.x86_64)  arch=linux.x86_64   sum=b7af85e41cc99489dcc21d66c6d5f3685138f06d34651e6d34b42ec6d54fe6f6 ;;
      Linux.aarch64) arch=linux.aarch64  sum=68a8133197a50beb8803f8d42f9908d1af1c5540d4bb05fdfca8c1fa47decefc ;;
      *) exec docker run --rm -v "$root:/repo" -w /repo "koalaman/shellcheck:$v" "$@" ;;
    esac
    cache="${XDG_CACHE_HOME:-$HOME/.cache}/concord-tools/shellcheck-$v"
    if [[ ! -x "$cache/shellcheck" ]]; then
      tmp="$(mktemp -d)"
      curl -fsSLo "$tmp/sc.tgz" "https://github.com/koalaman/shellcheck/releases/download/$v/shellcheck-$v.$arch.tar.gz"
      echo "$sum  $tmp/sc.tgz" | shasum -a 256 -c - >/dev/null
      tar -xzf "$tmp/sc.tgz" -C "$tmp"
      mkdir -p "$cache" && mv "$tmp/shellcheck-$v/shellcheck" "$cache/shellcheck"
      rm -rf "$tmp"
    fi
    exec "$cache/shellcheck" "$@" ;;
  *)
    echo "unknown tool: $tool" >&2; exit 2 ;;
esac
