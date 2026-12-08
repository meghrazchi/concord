#!/usr/bin/env bash
# Fails when a secret meant for SOPS is in Git in plaintext: every file named
# *.sops.yaml, *.sops.yml or *.sops.json must carry SOPS metadata (a top-level
# sops entry with a mac) and only ENC[...] values, and a Talos secrets bundle
# (talos-secrets*, or secrets.yaml from `talosctl gen secrets` under
# deploy/infra) or a talosconfig
# may exist only as such a file. DNSControl's creds.json must never exist in
# the tree (.gitignore; gitleaks has the same rule for history).
# Usage: scripts/check-sops-encrypted.sh [files...]   (default: git ls-files)
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
if (($# == 0)); then
  files=()
  while IFS= read -r f; do files+=("$f"); done < <(git ls-files --cached --others --exclude-standard)
else
  files=("$@")
fi
bad=0
for f in "${files[@]}"; do
  [[ -f "$f" ]] || continue
  base="$(basename "$f")"
  case "$base" in
    .sops.yaml) continue ;; # the rules file itself
    creds.json)
      echo "check-sops-encrypted: $f: DNSControl credentials never go in Git (CI writes creds.json with \$ENV references at run time)" >&2
      bad=1; continue ;;
    *.sops.yaml | *.sops.yml | *.sops.json) ;;
    talos-secrets* | talosconfig* | secrets.yaml | secrets.yml)
      # A chart template may be called secrets.yaml; only deploy/infra holds bundles.
      if [[ "$base" == secrets.y*ml && "$f" != deploy/infra/* ]]; then continue; fi
      echo "check-sops-encrypted: $f: a Talos secret outside SOPS; encrypt it as <name>.sops.yaml (sops -e, .sops.yaml)" >&2
      bad=1; continue ;;
    *) continue ;;
  esac
  # A SOPS file: metadata present, and every leaf value encrypted.
  if [[ "$base" == *.json ]]; then
    ok="$(jq -r 'if (.sops.mac // "") == "" then "nometa"
      elif ([del(.sops) | .. | scalars | tostring | select(startswith("ENC[") | not)] | length) > 0 then "plain"
      else "ok" end' "$f" 2>/dev/null || echo invalid)"
  else
    if ! grep -qE '^sops:' "$f" || ! grep -qE '^[[:space:]]+mac: ENC\[' "$f"; then
      ok=nometa
    else
      # Leaf values outside the sops block that are not ENC[...].
      ok="$(awk '/^sops:/{s=1; next} /^[^[:space:]#]/{s=0} !s && /:[[:space:]]+[^[:space:]]/ && !/:[[:space:]]+ENC\[/ && !/^[[:space:]]*#/ {p=1} END {print p ? "plain" : "ok"}' "$f")"
    fi
  fi
  case "$ok" in
    ok) ;;
    nometa) echo "check-sops-encrypted: $f: no SOPS metadata; it is plaintext. Encrypt it with sops -e -i (rules in .sops.yaml)" >&2; bad=1 ;;
    plain) echo "check-sops-encrypted: $f: has values that are not ENC[...]; re-encrypt it with sops" >&2; bad=1 ;;
    *) echo "check-sops-encrypted: $f: cannot be parsed" >&2; bad=1 ;;
  esac
done
exit "$bad"
