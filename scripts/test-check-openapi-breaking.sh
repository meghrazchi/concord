#!/usr/bin/env bash
# Tests scripts/check-openapi-breaking.sh in a throwaway repository: an added
# endpoint passes, a removed endpoint or a newly required field fails, a base
# without a spec passes, and a reviewed exception passes only with a reason.
set -euo pipefail
script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-openapi-breaking.sh"
tmp="$(mktemp -d)"; trap 'rm -rf "$tmp"' EXIT
g() { git -c user.name=t -c user.email=t@example.invalid -c init.defaultBranch=main "$@"; }
cd "$tmp"
g init -q
spec() { # spec <extra path item JSON> <required list>
  cat > api.json <<JSON
{"openapi":"3.0.3","info":{"title":"t","version":"1"},"paths":{
 "/v1/things":{"post":{"operationId":"createThing","requestBody":{"required":true,"content":{"application/json":{"schema":{
   "type":"object","required":[$2],"properties":{"name":{"type":"string"},"note":{"type":"string"}}}}}},
   "responses":{"200":{"description":"ok"}}}}$1}}
JSON
}
check() { "$script" main api.json exceptions.txt > out.txt 2>&1; }
OASDIFF="${OASDIFF:-go run github.com/oasdiff/oasdiff@v1.42.0}"
# change_line prints the exact exception line for the one error oasdiff reports.
change_line() {
  git show main:api.json > base.json
  # shellcheck disable=SC2086 # OASDIFF is a command with arguments
  $OASDIFF breaking -f singleline base.json api.json 2>/dev/null | grep '^error at' |
    sed -E 's/^error at [^,]*, in API //; s/ \[[a-z-]+\]\..*$//'
}

spec '' '"name"'
check || { echo "openapi-breaking: failed without a base spec" >&2; cat out.txt >&2; exit 1; }
g add api.json && g commit -q -m base

spec ',"/v1/other":{"get":{"operationId":"getOther","responses":{"200":{"description":"ok"}}}}' '"name"'
check || { echo "openapi-breaking: rejected an added endpoint" >&2; cat out.txt >&2; exit 1; }

spec '' '"name","note"'
if check; then echo "openapi-breaking: accepted a newly required request field" >&2; exit 1; fi

entry="$(change_line)"
printf '%s\n' "$entry" > exceptions.txt
if check; then echo "openapi-breaking: accepted an exception without a reason" >&2; exit 1; fi
grep -q 'has no "# reason:"' out.txt || { echo "openapi-breaking: no reason error" >&2; cat out.txt >&2; exit 1; }

printf '# reason: reviewed\n%s\n' "$entry" > exceptions.txt
check || { echo "openapi-breaking: rejected a reviewed exception" >&2; cat out.txt >&2; exit 1; }

printf '# reason: reviewed\n%s\nPOST /v1/gone removed something\n' "$entry" > exceptions.txt
check || { echo "openapi-breaking: failed on a stale exception" >&2; cat out.txt >&2; exit 1; }
grep -q 'stale exception.*/v1/gone' out.txt || { echo "openapi-breaking: stale exception not reported" >&2; cat out.txt >&2; exit 1; }
rm exceptions.txt

printf '{"openapi":"3.0.3","info":{"title":"t","version":"1"},"paths":{}}\n' > api.json
if check; then echo "openapi-breaking: accepted a removed endpoint" >&2; exit 1; fi
echo "check-openapi-breaking: ok"
