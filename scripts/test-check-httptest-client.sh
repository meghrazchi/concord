#!/usr/bin/env bash
# Tests scripts/check-httptest-client.sh: the default client or transport in a
# test file with an httptest server is refused; the server's own client, a
# justified line, and a file without an httptest server pass.
set -euo pipefail
check="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-httptest-client.sh"
t="$(mktemp -d)"; trap 'rm -rf "$t"' EXIT
cat >"$t/own_test.go" <<'GO'
srv := httptest.NewServer(h)
client := srv.Client()
GO
cat >"$t/justified_test.go" <<'GO'
srv := httptest.NewUnstartedServer(h)
// shared-transport-ok: the client is built and never dials.
c := corev1connect.New(http.DefaultClient, "http://core.test")
d := corev1connect.New(http.DefaultClient, "http://core.test") // shared-transport-ok: never dials
GO
cat >"$t/no_server_test.go" <<'GO'
resp, err := http.DefaultClient.Do(req)
GO
"$check" "$t" || { echo "FAIL: a compliant tree was refused" >&2; exit 1; }
cat >"$t/client_test.go" <<'GO'
srv := httptest.NewServer(h)
resp, err := http.DefaultClient.Do(req)
GO
cat >"$t/transport_test.go" <<'GO'
srv := httptest.NewUnstartedServer(h)
// shared-transport-ok: this one is excused
a := http.DefaultTransport
b := http.DefaultTransport
GO
if out="$("$check" "$t" 2>&1)"; then echo "FAIL: default client/transport passed" >&2; exit 1; fi
grep -q "client_test.go:2:" <<<"$out" || { echo "FAIL: wrong location: $out" >&2; exit 1; }
grep -q "transport_test.go:4:" <<<"$out" || { echo "FAIL: the second use after one excuse passed: $out" >&2; exit 1; }
if grep -q "transport_test.go:3:" <<<"$out"; then echo "FAIL: the justified line was refused" >&2; exit 1; fi
echo "ok: check-httptest-client"
