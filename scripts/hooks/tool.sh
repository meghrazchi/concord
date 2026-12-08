#!/usr/bin/env bash
# Runs a check tool the same way on every machine: the binary on PATH when
# installed, otherwise the pinned version CI uses: built with Go when the tool
# is written in Go, so a broken or missing Docker never disables a check;
# Docker or npx otherwise.
# Usage: scripts/hooks/tool.sh <golangci-lint|gitleaks|markdownlint|actionlint|kyverno|shellcheck|squawk|tofu|tflint|dnscontrol|trivy|otelcol|kubeconform|yq|kustomize|amtool> [args...]
#
# The release versions below are the ones CI installs (.github/workflows/infra.yml
# and dns.yml read them from here through `tool.sh --version <tool>`), so a
# version is bumped in one place.
set -euo pipefail
root="$(git rev-parse --show-toplevel)"
tool="$1"; shift

# Pinned release binaries: version, then "os.arch=sha256" per platform.
TOFU_VERSION=1.13.11
TFLINT_VERSION=0.66.0
DNSCONTROL_VERSION=5.11.0
TRIVY_VERSION=0.77.0
OTELCOL_VERSION=0.166.0
KUBECONFORM_VERSION=0.8.0
YQ_VERSION=4.54.3
# The kustomize Argo CD builds deploy/gitops/observability with is v5.
KUSTOMIZE_VERSION=5.8.1
# amtool of the Alertmanager release the victoria-metrics chart runs
# (global.versions.alertmanager of victoria-metrics-k8s-stack).
AMTOOL_VERSION=0.35.0

if [[ "$tool" == --version ]]; then
  case "$1" in
    tofu) echo "$TOFU_VERSION" ;;
    tflint) echo "$TFLINT_VERSION" ;;
    dnscontrol) echo "$DNSCONTROL_VERSION" ;;
    trivy) echo "$TRIVY_VERSION" ;;
    otelcol) echo "$OTELCOL_VERSION" ;;
    kubeconform) echo "$KUBECONFORM_VERSION" ;;
    yq) echo "$YQ_VERSION" ;;
    kustomize) echo "$KUSTOMIZE_VERSION" ;;
    amtool) echo "$AMTOOL_VERSION" ;;
    *) echo "no pinned version for $1" >&2; exit 2 ;;
  esac
  exit 0
fi

# fetch <name> <version> <url> <sha256> <path of the binary in the archive>:
# downloads a release archive once, verifies it, and prints the cached binary.
fetch() {
  local name="$1" v="$2" url="$3" sum="$4" member="$5"
  local cache="${XDG_CACHE_HOME:-$HOME/.cache}/concord-tools/$name-$v"
  if [[ ! -x "$cache/$name" ]]; then
    local tmp; tmp="$(mktemp -d)"
    curl -fsSLo "$tmp/a" "$url"
    echo "$sum  $tmp/a" | shasum -a 256 -c - >/dev/null
    case "$url" in
      *.zip) unzip -q -o "$tmp/a" "$member" -d "$tmp/x" ;;
      *) mkdir -p "$tmp/x" && tar -xzf "$tmp/a" -C "$tmp/x" "$member" ;;
    esac
    mkdir -p "$cache" && mv "$tmp/x/$member" "$cache/$name" && chmod +x "$cache/$name"
    rm -rf "$tmp"
  fi
  echo "$cache/$name"
}
platform="$(uname -s).$(uname -m)"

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
  tofu)
    # OpenTofu (deploy/infra). A different tofu on PATH is not used: the
    # lock files and fmt output depend on the version.
    v="$TOFU_VERSION"
    case "$platform" in
      Darwin.arm64)  a=darwin_arm64 sum=4566b9368d342ea4761705f2b617a05af78fac37970aa9e7b572bd5027c50449 ;;
      Darwin.x86_64) a=darwin_amd64 sum=52cb9745f7d2c0c60429afa2f775c5462345baed6888168c1df42b8ac32d873e ;;
      Linux.x86_64)  a=linux_amd64  sum=3bbd03884e96daa05e11c94ae3d785ba4506d945993c636868eb9b847e3298ba ;;
      Linux.aarch64) a=linux_arm64  sum=9ac9aba534832edfa9d667a818841374ec04c3355dd22d746fc3ca66a50f4c6a ;;
      *) echo "tofu: unsupported platform $platform" >&2; exit 1 ;;
    esac
    exec "$(fetch tofu "$v" "https://github.com/opentofu/opentofu/releases/download/v$v/tofu_${v}_$a.zip" "$sum" tofu)" "$@" ;;
  tflint)
    v="$TFLINT_VERSION"
    case "$platform" in
      Darwin.arm64)  a=darwin_arm64 sum=859b26af07ead7e65cee7eec9d050b2e2571dc28395b7a39191cae088cd67803 ;;
      Darwin.x86_64) a=darwin_amd64 sum=e2d98b60adb2602a252ee9efb036e237edf13c8fda91f4d513d3357e1a01a889 ;;
      Linux.x86_64)  a=linux_amd64  sum=22be11cadc25cd02401e94c0ccc91aa63467debb8485c2a755d98f4c0a9d1e2e ;;
      Linux.aarch64) a=linux_arm64  sum=1105a0a5ddee7cdac7957a3475571a946b839192ea1bc0c722c6c4686001067e ;;
      *) echo "tflint: unsupported platform $platform" >&2; exit 1 ;;
    esac
    exec "$(fetch tflint "$v" "https://github.com/terraform-linters/tflint/releases/download/v$v/tflint_$a.zip" "$sum" tflint)" "$@" ;;
  dnscontrol)
    # DNSControl (deploy/dns). check and print-ir need no credentials.
    v="$DNSCONTROL_VERSION"
    case "$platform" in
      Darwin.*)      a=darwin_all  sum=e2e3bdbc5cbd99cbee94f0db7c4b22824c2b15e0839a07b0fed702e4e30dac2a ;;
      Linux.x86_64)  a=linux_amd64 sum=4e70606466e0cf16249aa5f55cd800b33a9b20cf36aa386aab256106a6c69e9b ;;
      Linux.aarch64) a=linux_arm64 sum=903fac8327efc644d25a8161b1d7126ab25830fb1ca26ed3180e0277b2fe2b10 ;;
      *) echo "dnscontrol: unsupported platform $platform" >&2; exit 1 ;;
    esac
    exec "$(fetch dnscontrol "$v" "https://github.com/StackExchange/dnscontrol/releases/download/v$v/dnscontrol_${v}_$a.tar.gz" "$sum" dnscontrol)" "$@" ;;
  trivy)
    # Misconfiguration scan of deploy/infra (CI: aquasecurity/trivy-action at this version).
    v="$TRIVY_VERSION"
    case "$platform" in
      Darwin.arm64)  a=macOS-ARM64 sum=83a0ed9b360e31c07b9bdfed3dadea01136f83fbe3b7f6f57112b2aa033783c5 ;;
      Darwin.x86_64) a=macOS-64bit sum=80418b41b3371b2013a28d438f6051e0d430ba6619a71efb4bcb423b367fdfd7 ;;
      Linux.x86_64)  a=Linux-64bit sum=c9504e6ff8184b91e8e7266c84ad8538f76347f1e5488e07cb083855883cd9a6 ;;
      Linux.aarch64) a=Linux-ARM64 sum=fd74c0251b136a68532f1cdbe38c3a52c2da1b4f11b0b81f643babfbc36ca595 ;;
      *) echo "trivy: unsupported platform $platform" >&2; exit 1 ;;
    esac
    exec "$(fetch trivy "$v" "https://github.com/aquasecurity/trivy/releases/download/v$v/trivy_${v}_$a.tar.gz" "$sum" trivy)" "$@" ;;
  otelcol)
    # OpenTelemetry Collector (contrib distribution), to validate and run
    # deploy/observability/collector. Deploy the collector image at this version.
    if command -v otelcol-contrib >/dev/null; then exec otelcol-contrib "$@"; fi
    v="$OTELCOL_VERSION"
    case "$platform" in
      Darwin.arm64)  a=darwin_arm64 sum=b7d9e47c0a09572eebc314ddebcea8773608bd3910d06164c57eb46bbc09adad ;;
      Darwin.x86_64) a=darwin_amd64 sum=7cfc362e71824d6103b8a2486b04223e50268083f6519568eb399bfc2c4358cd ;;
      Linux.x86_64)  a=linux_amd64  sum=928cb39c115d428c53211818b7e33cd8b26810b8896dc74e0bd13b8d1457c391 ;;
      Linux.aarch64) a=linux_arm64  sum=595e0f99e24d6e161f6fb4a0deea28ac18c4b93c5a4ee482fd3c0f85cbf15582 ;;
      *) exec docker run --rm -v "$root:/repo" -w /repo "otel/opentelemetry-collector-contrib:$v" "$@" ;;
    esac
    exec "$(fetch otelcol-contrib "$v" "https://github.com/open-telemetry/opentelemetry-collector-releases/releases/download/v$v/otelcol-contrib_${v}_$a.tar.gz" "$sum" otelcol-contrib)" "$@" ;;
  kubeconform|yq|kustomize|amtool)
    # Go tools at the version CI pins, built once per user. A binary on
    # PATH is used only when it is that exact version.
    case "$tool" in
      amtool) v="v$AMTOOL_VERSION"; mod=github.com/prometheus/alertmanager/cmd/amtool; vflag=--version ;;
      kubeconform) v="v$KUBECONFORM_VERSION"; mod=github.com/yannh/kubeconform/cmd/kubeconform; vflag=-v ;;
      yq) v="v$YQ_VERSION"; mod=github.com/mikefarah/yq/v4; vflag=--version ;;
      kustomize) v="v$KUSTOMIZE_VERSION"; mod=sigs.k8s.io/kustomize/kustomize/v5; vflag=version ;;
    esac
    bin="$(command -v "$tool" || true)"
    if [[ -n "$bin" ]] && "$bin" "$vflag" 2>/dev/null | grep -q "${v#v}"; then exec "$bin" "$@"; fi
    cache="${XDG_CACHE_HOME:-$HOME/.cache}/concord-tools/$tool-$v"
    [[ -x "$cache/$tool" ]] || GOBIN="$cache" GOFLAGS="" go install "$mod@$v"
    exec "$cache/$tool" "$@" ;;
  *)
    echo "unknown tool: $tool" >&2; exit 2 ;;
esac
