#!/usr/bin/env bash
# Tests scripts/check-sops-encrypted.sh: encrypted SOPS files pass; plaintext
# ones, half-encrypted ones, a stray Talos secrets bundle or talosconfig and
# a DNSControl creds.json fail.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-sops-encrypted.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
git -C "$tmp" init -q
run() { (cd "$tmp" && "$script" "$@") >/dev/null 2>&1; }
pass() { run "${@:2}" || { echo "check-sops-encrypted: rejected $1" >&2; exit 1; }; }
fail() { if run "${@:2}"; then echo "check-sops-encrypted: accepted $1" >&2; exit 1; fi; }

cat > "$tmp/good.sops.yaml" <<'Y'
cluster:
    id: ENC[AES256_GCM,data:abc=,iv:x=,tag:y=,type:str]
    secret: ENC[AES256_GCM,data:def=,iv:x=,tag:y=,type:str]
sops:
    age:
        - recipient: age1example
          enc: |
            -----BEGIN AGE ENCRYPTED FILE-----
            c2FtcGxl
            -----END AGE ENCRYPTED FILE-----
    lastmodified: "2026-12-08T00:00:00Z"
    mac: ENC[AES256_GCM,data:mac=,iv:x=,tag:y=,type:str]
    version: 3.13.3
Y
pass "an encrypted YAML file" good.sops.yaml

printf 'cluster:\n    id: abc\n    secret: plain-value\n' > "$tmp/plain.sops.yaml"
fail "a plaintext .sops.yaml" plain.sops.yaml

sed 's/secret: ENC\[[^]]*\]/secret: plain-value/' "$tmp/good.sops.yaml" > "$tmp/half.sops.yaml"
fail "a partly plaintext file" half.sops.yaml

echo '{"token": "ENC[AES256_GCM,data:a=]", "sops": {"mac": "ENC[AES256_GCM,data:m=]"}}' > "$tmp/good.sops.json"
pass "an encrypted JSON file" good.sops.json
echo '{"token": "plain", "sops": {"mac": "ENC[AES256_GCM,data:m=]"}}' > "$tmp/bad.sops.json"
fail "a JSON file with a plaintext value" bad.sops.json

mkdir -p "$tmp/deploy"
printf 'cluster:\n  id: x\n' > "$tmp/deploy/talos-secrets.yaml"
fail "a Talos secrets bundle outside SOPS" deploy/talos-secrets.yaml
mkdir -p "$tmp/deploy/infra/envs/x" "$tmp/deploy/charts/c/templates"
printf 'cluster:\n  id: x\n' > "$tmp/deploy/infra/envs/x/secrets.yaml"
fail "a talosctl secrets.yaml under deploy/infra" deploy/infra/envs/x/secrets.yaml
printf 'kind: Secret\n' > "$tmp/deploy/charts/c/templates/secrets.yaml"
pass "a chart template called secrets.yaml" deploy/charts/c/templates/secrets.yaml
printf 'context: x\n' > "$tmp/talosconfig"
fail "a talosconfig" talosconfig
echo '{}' > "$tmp/creds.json"
fail "a DNSControl creds.json" creds.json

printf 'creation_rules: []\n' > "$tmp/.sops.yaml"
pass "the .sops.yaml rules file" .sops.yaml
