#!/usr/bin/env bash
# Tests scripts/check-bucket-declarations.sh on throwaway repositories: a
# declared bucket with a ttl or a "No TTL:" reason passes; a bucket a chart or
# Go default names but createBuckets lacks, and a declared bucket without ttl
# or reason, fail.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-bucket-declarations.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT

# fixture <dir> <buckets yaml lines>: a repository with one chart using bucket-a.
fixture() {
  local dir="$1" buckets="$2"
  mkdir -p "$dir/deploy/gitops/platform" "$dir/deploy/charts/app" "$dir/internal/app" "$dir/cmd" "$dir/pkg"
  printf 'createBuckets:\n%s\ns3:\n  tlsSecret: x\n' "$buckets" >"$dir/deploy/gitops/platform/seaweedfs.values.yaml"
  printf 'env:\n  # APP_S3_BUCKET: bucket-a\n' >"$dir/deploy/charts/app/values.yaml"
  printf 'package app\n' >"$dir/internal/app/app.go"
}

fixture "$t/ok" '  - name: bucket-a
    ttl: 7d
  # No TTL: the mail server owns the deletion.
  - name: bucket-b'
"$check" "$t/ok" || { echo "FAIL: declared buckets with a ttl or a reason were refused" >&2; exit 1; }

fixture "$t/undeclared" '  - name: bucket-z
    ttl: 7d'
if out="$("$check" "$t/undeclared" 2>&1)"; then echo "FAIL: an undeclared chart bucket passed" >&2; exit 1; fi
grep -q "bucket-a is not declared" <<<"$out" || { echo "FAIL: wrong message: $out" >&2; exit 1; }

fixture "$t/nottl" '  - name: bucket-a
    anonymousRead: false'
if out="$("$check" "$t/nottl" 2>&1)"; then echo "FAIL: a bucket without ttl or reason passed" >&2; exit 1; fi
grep -q "bucket bucket-a has no ttl" <<<"$out" || { echo "FAIL: wrong message: $out" >&2; exit 1; }

fixture "$t/godefault" '  - name: bucket-a
    ttl: 7d'
printf 'package app\ntype C struct {\n\tS3Bucket string `env:"S3_BUCKET" envDefault:"bucket-go"`\n}\n' >"$t/godefault/internal/app/app.go"
if out="$("$check" "$t/godefault" 2>&1)"; then echo "FAIL: an undeclared Go default bucket passed" >&2; exit 1; fi
grep -q "bucket-go is not declared" <<<"$out" || { echo "FAIL: wrong message: $out" >&2; exit 1; }

echo "ok: check-bucket-declarations"
