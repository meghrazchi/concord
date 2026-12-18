package httpapi_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	sessionToken = "cses_session-token-for-the-console"
	consoleHost  = "console.example.test"
)

// csrfFor is the CSRF token the console reads from GET /console/v1/session.
func csrfFor(session string) string {
	m := hmac.New(sha256.New, []byte(session))
	m.Write([]byte("concord-csrf-v1"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func newSessionAPI(t *testing.T, mutate ...func(*httpapi.Options)) (*httpapi.API, *fakeCore) {
	t.Helper()
	return newAPI(t, func(o *httpapi.Options) {
		o.ConsoleToken, o.ConsoleOrigin = consoleToken, consoleOrigin
		for _, m := range mutate {
			m(o)
		}
	})
}

// sessionCall is one /v1 request the console makes: the cookie, on the
// console host, with the Origin and CSRF header a browser script sends.
// Each case changes what it needs to break.
type sessionCall struct {
	method, path, body string
	host               string
	origin             string
	csrf               string
	cookie             string
	org                string
	headers            map[string]string
}

func consoleCall(method, path string) sessionCall {
	return sessionCall{
		method: method, path: path, host: consoleHost, origin: consoleOrigin,
		csrf: csrfFor(sessionToken), cookie: sessionToken,
	}
}

func (c sessionCall) send(t *testing.T, api http.Handler) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), c.method, c.path, strings.NewReader(c.body))
	req.Host = c.host
	if c.origin != "" {
		req.Header.Set("Origin", c.origin)
	}
	if c.csrf != "" {
		req.Header.Set(httpapi.CSRFHeader, c.csrf)
	}
	if c.cookie != "" {
		req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: c.cookie})
	}
	if c.org != "" {
		req.Header.Set(httpapi.OrgHeader, c.org)
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	return rec
}

func TestSessionOnV1(t *testing.T) {
	t.Parallel()
	createDomain := func(c sessionCall) sessionCall {
		c.method, c.path, c.body = "POST", "/v1/domains", `{"name":"example.com"}`
		c.headers = map[string]string{"Idempotency-Key": "k-1"}
		return c
	}
	tests := []struct {
		name       string
		call       sessionCall
		wantStatus int
		wantReason string
		// wantForwarded is whether the core was called with the session.
		wantForwarded bool
	}{
		{name: "safe request on the console host", call: consoleCall("GET", "/v1/domains"), wantStatus: 200, wantForwarded: true},
		{name: "safe request needs no CSRF token and no Origin", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.csrf, c.origin = "", ""
			return c
		}(), wantStatus: 200, wantForwarded: true},
		{name: "host is compared without regard to case", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.host = "CONSOLE.Example.Test"
			return c
		}(), wantStatus: 200, wantForwarded: true},
		{name: "unsafe request with CSRF token and Origin", call: createDomain(consoleCall("", "")), wantStatus: 201, wantForwarded: true},
		{name: "session ignored on another host", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.host = "api.example.test"
			return c
		}(), wantStatus: 401, wantReason: string(reason.Unauthenticated)},
		{name: "session ignored on a host that only ends like the console host", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.host = "evil." + consoleHost
			return c
		}(), wantStatus: 401, wantReason: string(reason.Unauthenticated)},
		{name: "no cookie, no key", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.cookie = ""
			return c
		}(), wantStatus: 401, wantReason: string(reason.Unauthenticated)},
		{name: "unsafe request without CSRF token", call: func() sessionCall {
			c := createDomain(consoleCall("", ""))
			c.csrf = ""
			return c
		}(), wantStatus: 403, wantReason: string(reason.UnauthorizedScope)},
		{name: "unsafe request with another session's CSRF token", call: func() sessionCall {
			c := createDomain(consoleCall("", ""))
			c.csrf = csrfFor("cses_some-other-session")
			return c
		}(), wantStatus: 403, wantReason: string(reason.UnauthorizedScope)},
		{name: "unsafe request without Origin", call: func() sessionCall {
			c := createDomain(consoleCall("", ""))
			c.origin = ""
			return c
		}(), wantStatus: 403, wantReason: string(reason.UnauthorizedScope)},
		{name: "unsafe request from another origin", call: func() sessionCall {
			c := createDomain(consoleCall("", ""))
			c.origin = "https://evil.example.test"
			return c
		}(), wantStatus: 403, wantReason: string(reason.UnauthorizedScope)},
		{name: "every unsafe method is checked", call: func() sessionCall {
			c := consoleCall("DELETE", "/v1/domains/dom_1")
			c.csrf = ""
			return c
		}(), wantStatus: 403, wantReason: string(reason.UnauthorizedScope)},
		{name: "organization named by the console is forwarded", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.org = "org_second"
			return c
		}(), wantStatus: 200, wantForwarded: true},
		{name: "oversized organization name", call: func() sessionCall {
			c := consoleCall("GET", "/v1/domains")
			c.org = strings.Repeat("o", 200)
			return c
		}(), wantStatus: 400, wantReason: string(reason.InvalidArgument)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, core := newSessionAPI(t)
			rec := tc.call.send(t, api)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			if tc.wantReason != "" {
				assert.Equal(t, tc.wantReason, decode(t, rec)["reason"])
			}
			if !tc.wantForwarded {
				assert.Zero(t, core.callCount(), "a refused request never reaches the core")
				return
			}
			got := core.last()
			assert.Equal(t, "Bearer "+consoleToken, got.auth, "the core sees the console service token as the bearer")
			assert.Equal(t, sessionToken, got.session)
			assert.Equal(t, tc.call.org, got.org, "the organization comes from the console's choice, checked by the core")
		})
	}
}

func TestSessionNeverMixesWithAPIKey(t *testing.T) {
	t.Parallel()
	api, core := newSessionAPI(t)
	call := consoleCall("POST", "/v1/domains")
	call.body = `{"name":"example.com"}`
	// An Authorization header selects the API-key path: the cookie is
	// ignored, so neither CSRF token nor Origin is asked for, and the core
	// gets the key and no session.
	call.csrf, call.origin = "", ""
	call.headers = map[string]string{
		"Authorization": "Bearer " + testKey, "Idempotency-Key": "k-1",
		"X-Concord-Session": "cses_forged", "X-Concord-Org": "org_forged",
	}
	rec := call.send(t, api)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	got := core.last()
	assert.Equal(t, "Bearer "+testKey, got.auth)
	assert.Empty(t, got.session, "a client-supplied session header is never forwarded")
	assert.Empty(t, got.org)
}

func TestSessionIgnoredWhenConsoleIsOff(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	rec := consoleCall("GET", "/v1/domains").send(t, api)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Zero(t, core.callCount())
}

func TestSessionOnlyOnRESTRoutes(t *testing.T) {
	t.Parallel()
	api, core := newSessionAPI(t)
	for _, path := range []string{"/console/v1/nothing", "/v1/tools/list", "/v1x/domains"} {
		rec := consoleCall("GET", path).send(t, api)
		assert.NotEqual(t, http.StatusOK, rec.Code, path)
		assert.Zero(t, core.callCount(), path)
	}
}

// The core is the authority for the member's role, the organization and the
// session's life: what it refuses, the console is refused with.
func TestSessionCoreRefusals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantReason string
	}{
		"role without the scope": {reason.Errorf(reason.UnauthorizedScope, "no"), 403, string(reason.UnauthorizedScope)},
		"expired or revoked":     {reason.Errorf(reason.Unauthenticated, "no"), 401, string(reason.Unauthenticated)},
		"not a member":           {reason.Errorf(reason.NotFound, "no"), 404, string(reason.NotFound)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, core := newSessionAPI(t)
			core.setFail(tc.err)
			rec := consoleCall("GET", "/v1/domains").send(t, api)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tc.wantReason, decode(t, rec)["reason"])
		})
	}
}

func TestSessionRateLimitIsPerSession(t *testing.T) {
	t.Parallel()
	api, _ := newSessionAPI(t, func(o *httpapi.Options) { o.RateLimit = httpapi.RateLimit{Rate: 0.001, Burst: 1} })
	first := consoleCall("GET", "/v1/domains")
	other := consoleCall("GET", "/v1/domains")
	other.cookie = "cses_another-session-token"

	assert.Equal(t, http.StatusOK, first.send(t, api).Code)
	limited := first.send(t, api)
	assert.Equal(t, http.StatusTooManyRequests, limited.Code, "the same session is limited")
	assert.Equal(t, http.StatusOK, other.send(t, api).Code, "another session has its own bucket")
}
