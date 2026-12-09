package oauth

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestValidateRedirectURI(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{
		"https://app.example.test/cb", "https://app.example.test:8443/cb?x=1", "http://127.0.0.1/cb",
		"http://127.0.0.1:3000/cb", "http://[::1]:3000/cb", "http://localhost:6274/oauth/callback",
	} {
		require.NoError(t, ValidateRedirectURI(ok), ok)
	}
	for _, bad := range []string{
		"", "http://app.example.test/cb", "https://app.example.test/cb#frag", "https://*.example.test/cb",
		"https://user:pw@app.example.test/cb", "javascript:alert(1)", "myapp:/cb", "myapp://cb",
		"https:///cb", "/relative", "https://app.example.test/c b", "https://app.example.test/é",
		"https://[fe80::1%25en0]/cb", "http://127.0.0.2/cb", "http://localhost.evil.test/cb",
		"https://" + strings.Repeat("a", MaxURILen) + ".test/", "https://:443/cb", "ht tp://x/",
	} {
		err := ValidateRedirectURI(bad)
		requireCode(t, err, ErrInvalidRedirectURI, false)
	}
}

func TestMatchRedirectURI(t *testing.T) {
	t.Parallel()
	reg := []string{"https://app.example.test/cb", "http://127.0.0.1/cb?x=1", "http://localhost:3000/cb", "http://[::1]/cb"}
	for req, want := range map[string]bool{
		"https://app.example.test/cb":          true,
		"https://app.example.test/cb/":         false,
		"https://APP.example.test/cb":          false,
		"https://app.example.test:443/cb":      false,
		"https://app.example.test/cb?x=1":      false,
		"http://app.example.test/cb":           false,
		"http://127.0.0.1:51000/cb?x=1":        true,
		"http://127.0.0.1/cb?x=1":              true,
		"http://127.0.0.1:51000/cb":            false,
		"http://127.0.0.1:51000/cb?x=2":        false,
		"http://localhost:4000/cb":             true,
		"http://localhost:4000/other":          false,
		"http://127.0.0.1:3000/cb":             false,
		"http://[::1]:9/cb":                    true,
		"https://127.0.0.1:51000/cb?x=1":       false,
		"":                                     false,
		"http://127.0.0.1:51000/cb?x=1#f":      false,
		"http://user@127.0.0.1:51000/cb?x=1":   false,
		"http://localhost.evil.test:4000/cb":   false,
		"http://127.0.0.1:51000/%63b?x=1":      false,
		"http://127.0.0.1:51000/cb?x=1&x=1":    false,
		"http://127.0.0.1:51000/../cb?x=1":     false,
		"http://127.0.0.1:51000/cb/../cb?x=1":  false,
		"http://127.0.0.1:not-a-port/cb?x=1":   false,
		"https://app.example.test/cb\x00":      false,
		"http://127.0.0.1:51000/cb?x=1\n":      false,
		"HTTP://127.0.0.1:51000/cb?x=1":        false,
		"http://127.0.0.1:51000/cb?x=1&":       false,
		"http://[::1]:9/cb?":                   false,
		"http://127.0.0.1:51000/CB?x=1":        false,
		"http://127.0.0.1.:51000/cb?x=1":       false,
		"http://0x7f.0.0.1:51000/cb?x=1":       false,
		"http://2130706433:51000/cb?x=1":       false,
		"http://[::ffff:127.0.0.1]:1/cb?x=1":   false,
		"http://127.0.0.1:51000/cb?X=1":        false,
		"http://127.0.0.1:51000/cb;p?x=1":      false,
		"http://localhost:4000/cb?":            false,
		"http://localhost:4000//cb":            false,
		"http://127.0.0.1:51000\\@evil/cb?x=1": false,
	} {
		got, ok := MatchRedirectURI(reg, req)
		assert.Equal(t, want, ok, "%q", req)
		if ok {
			assert.Equal(t, req, got)
		}
	}
	_, ok := MatchRedirectURI([]string{"%zz", "http://127.0.0.1:x/cb"}, "http://127.0.0.1:1/cb")
	assert.False(t, ok)
}

func TestCanonicalResource(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://mcp.example.test/mcp":      "https://mcp.example.test/mcp",
		"HTTPS://MCP.Example.TEST/mcp/":     "https://mcp.example.test/mcp",
		"https://mcp.example.test/":         "https://mcp.example.test",
		"https://mcp.example.test":          "https://mcp.example.test",
		"http://localhost:8081/mcp":         "http://localhost:8081/mcp",
		"https://mcp.example.test/MCP":      "https://mcp.example.test/MCP",
		"https://mcp.example.test/a%2Fb///": "https://mcp.example.test/a%2Fb",
	} {
		got, ok := CanonicalResource(in)
		require.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{
		"", "mcp.example.test", "ftp://mcp.example.test", "https://mcp.example.test/mcp?x=1",
		"https://mcp.example.test/mcp#f", "https://u@mcp.example.test/", "https:///mcp", "urn:x:y",
		"https://mcp.example.test/ mcp", "https://*.example.test/", "https://:1/", "%zz",
		"https://" + strings.Repeat("a", MaxURILen),
		// Within the bound as given, beyond it once escaped.
		"http://0/" + strings.Repeat("|", MaxURILen-len("http://0/")),
	} {
		_, ok := CanonicalResource(bad)
		assert.False(t, ok, bad)
	}
}

func TestPKCE(t *testing.T) {
	t.Parallel()
	// RFC 7636 Appendix B.
	const verifier, expectedChallenge = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	assert.True(t, ValidChallenge(expectedChallenge))
	assert.True(t, VerifyPKCE(verifier, expectedChallenge))
	assert.True(t, VerifyPKCE(strings.Repeat("~", 128), challenge(strings.Repeat("~", 128))))
	for name, tc := range map[string][2]string{
		"wrong verifier":    {verifier + "x", expectedChallenge},
		"short verifier":    {verifier[:42], challenge(verifier[:42])},
		"long verifier":     {strings.Repeat("a", 129), challenge(strings.Repeat("a", 129))},
		"bad charset":       {verifier[:42] + "+", challenge(verifier[:42] + "+")},
		"verifier as plain": {expectedChallenge, expectedChallenge},
		"padded challenge":  {verifier, expectedChallenge + "="},
		"bad challenge":     {verifier, strings.Repeat("!", 43)},
		"non-canonical b64": {verifier, expectedChallenge[:42] + "N"},
		"empty":             {"", ""},
	} {
		assert.False(t, VerifyPKCE(tc[0], tc[1]), name)
	}
	assert.False(t, ValidChallenge(expectedChallenge[:42]))
}

func TestParseAndFormatScope(t *testing.T) {
	t.Parallel()
	got, err := ParseScope("  send:tx\tdns:read send:tx ")
	require.NoError(t, err)
	assert.Equal(t, []model.Scope{model.ScopeSendTx, model.ScopeDNSRead}, got)
	assert.Equal(t, "send:tx dns:read", FormatScope(got))
	all, err := ParseScope("")
	require.NoError(t, err)
	assert.Equal(t, model.OAuthScopes(), all)
	for _, s := range all {
		assert.True(t, s.OAuthGrantable())
		assert.NotEqual(t, model.ScopeSendMkt, s, "marketing sends stay with keys")
	}
	for _, bad := range []string{"send:mkt", "audit:write", "member:write", "credential:write", "nope", strings.Repeat("a", MaxScopeLen+1), "\xff"} {
		_, err := ParseScope(bad)
		requireCode(t, err, ErrInvalidScope, true)
	}
	_, err = ParseScope(strings.Repeat("x", 300))
	require.Error(t, err)
	assert.Less(t, len(err.Error()), 200, "a hostile scope is truncated in the message")
}

func TestValidateRegistration(t *testing.T) {
	t.Parallel()
	name, uris, err := ValidateRegistration(Registration{
		ClientName: "  Claude Desktop  ", RedirectURIs: []string{redirect, redirect, loopback},
		GrantTypes: []string{GrantAuthorizationCode, GrantRefreshToken}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "none",
	})
	require.NoError(t, err)
	assert.Equal(t, "Claude Desktop", name)
	assert.Equal(t, []string{redirect, loopback}, uris)

	tooMany := make([]string, MaxRedirectURIs+1)
	for i := range tooMany {
		tooMany[i] = redirect
	}
	for name, tc := range map[string]struct {
		in   Registration
		code string
	}{
		"secret client":  {Registration{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "private_key_jwt"}, ErrInvalidClientMetadata},
		"implicit":       {Registration{RedirectURIs: []string{redirect}, GrantTypes: []string{"implicit"}}, ErrInvalidClientMetadata},
		"refresh only":   {Registration{RedirectURIs: []string{redirect}, GrantTypes: []string{GrantRefreshToken}}, ErrInvalidClientMetadata},
		"token response": {Registration{RedirectURIs: []string{redirect}, ResponseTypes: []string{"token"}}, ErrInvalidClientMetadata},
		"long name":      {Registration{ClientName: strings.Repeat("n", MaxClientNameLen+1), RedirectURIs: []string{redirect}}, ErrInvalidClientMetadata},
		"bidi name":      {Registration{ClientName: "Good\u202eliveD", RedirectURIs: []string{redirect}}, ErrInvalidClientMetadata},
		"zero width":     {Registration{ClientName: "Goo\u200bgle", RedirectURIs: []string{redirect}}, ErrInvalidClientMetadata},
		"newline":        {Registration{ClientName: "a\nb", RedirectURIs: []string{redirect}}, ErrInvalidClientMetadata},
		"invalid utf8":   {Registration{ClientName: "a\xffb", RedirectURIs: []string{redirect}}, ErrInvalidClientMetadata},
		"no uris":        {Registration{}, ErrInvalidRedirectURI},
		"too many uris":  {Registration{RedirectURIs: tooMany}, ErrInvalidRedirectURI},
		"bad uri":        {Registration{RedirectURIs: []string{redirect, "http://evil.test/"}}, ErrInvalidRedirectURI},
	} {
		_, _, err := ValidateRegistration(tc.in)
		requireCode(t, err, tc.code, false)
		_ = name
	}
	n, _, err := ValidateRegistration(Registration{ClientName: "Ünïcode 名前 ok", RedirectURIs: []string{redirect}})
	require.NoError(t, err)
	assert.Equal(t, "Ünïcode 名前 ok", n)
}

// The parsers below take attacker-controlled input from unauthenticated
// endpoints; they must never panic and must keep their invariants.

func FuzzValidateRedirectURI(f *testing.F) {
	for _, s := range []string{redirect, loopback, "http://[::1]:1/x", "https://a@b/", "x:", "https://h/#", "%"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if ValidateRedirectURI(raw) != nil {
			return
		}
		if !strings.HasPrefix(raw, "https://") && !strings.HasPrefix(raw, "http://") {
			t.Fatalf("accepted a non-http(s) redirect %q", raw)
		}
		if strings.ContainsAny(raw, "#* \x00") || len(raw) > MaxURILen {
			t.Fatalf("accepted %q", raw)
		}
		if got, ok := MatchRedirectURI([]string{raw}, raw); !ok || got != raw {
			t.Fatalf("a registered redirect must match itself: %q", raw)
		}
	})
}

func FuzzMatchRedirectURI(f *testing.F) {
	f.Add("http://127.0.0.1/cb", "http://127.0.0.1:5000/cb")
	f.Add(redirect, redirect+"/")
	f.Add("http://localhost/cb?a=b", "http://localhost:1/cb?a=b")
	f.Fuzz(func(t *testing.T, registered, requested string) {
		got, ok := MatchRedirectURI([]string{registered}, requested)
		if !ok {
			return
		}
		if got != requested {
			t.Fatalf("match must return the request unchanged")
		}
		if got == registered {
			return
		}
		// Only the loopback port may differ.
		if !strings.HasPrefix(requested, "http://") || ValidateRedirectURI(requested) != nil {
			t.Fatalf("non-exact match of a non-loopback URI: %q for %q", requested, registered)
		}
	})
}

func FuzzCanonicalResource(f *testing.F) {
	for _, s := range []string{resource, "HTTPS://A/b/", "http://x:1", "https://a/?", "https://a/%2F"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		c, ok := CanonicalResource(raw)
		if !ok {
			return
		}
		again, ok := CanonicalResource(c)
		if !ok || again != c {
			t.Fatalf("not idempotent: %q -> %q -> %q", raw, c, again)
		}
		if strings.ContainsAny(c, "?#@ ") && strings.ContainsAny(c[strings.Index(c, "://")+3:], "?#") {
			t.Fatalf("canonical resource with query or fragment: %q", c)
		}
	})
}

func FuzzParseScope(f *testing.F) {
	f.Add("send:tx dns:read")
	f.Add("")
	f.Add("send:mkt")
	f.Fuzz(func(t *testing.T, raw string) {
		scopes, err := ParseScope(raw)
		if err != nil {
			return
		}
		for _, s := range scopes {
			if !s.OAuthGrantable() {
				t.Fatalf("parsed a non-grantable scope %q", s)
			}
		}
	})
}

func FuzzVerifyPKCE(f *testing.F) {
	f.Add(verifier, challenge(verifier))
	f.Add("", "")
	f.Fuzz(func(t *testing.T, v, c string) {
		if VerifyPKCE(v, c) && c != challenge(v) {
			t.Fatalf("verified a wrong pair")
		}
	})
}

func FuzzValidateRegistration(f *testing.F) {
	f.Add("Client", redirect, "authorization_code", "none")
	f.Add("\u202e", "http://x/", "implicit", "client_secret_basic")
	f.Fuzz(func(t *testing.T, name, uri, grant, auth string) {
		n, uris, err := ValidateRegistration(Registration{ClientName: name, RedirectURIs: []string{uri}, GrantTypes: []string{grant}, TokenEndpointAuthMethod: auth})
		if err != nil {
			return
		}
		if n == "" || len([]rune(n)) > MaxClientNameLen || len(uris) != 1 || ValidateRedirectURI(uris[0]) != nil {
			t.Fatalf("accepted %q %q", n, uris)
		}
	})
}
