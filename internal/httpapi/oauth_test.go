package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// fakeOAuth is a scriptable OAuthService: err, when set, is returned by
// every call; otherwise each call answers a fixed success.
type fakeOAuth struct {
	corev1connect.UnimplementedOAuthServiceHandler

	mu       sync.Mutex
	err      error
	tokens   []string
	sessions []string
	last     *corev1.AuthorizeRequest
	register *corev1.RegisterClientRequest
}

func (f *fakeOAuth) fail(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }

func (f *fakeOAuth) check(h http.Header) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, h.Get("Authorization"))
	return f.err
}

func (f *fakeOAuth) RegisterClient(_ context.Context, r *connect.Request[corev1.RegisterClientRequest]) (*connect.Response[corev1.RegisterClientResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.register = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&corev1.RegisterClientResponse{Client: &corev1.OAuthClient{
		Id: "ocl_1", Name: r.Msg.GetClientName(), RedirectUris: r.Msg.GetRedirectUris(), CreateTime: timestamppb.Now(),
	}}), nil
}

func (f *fakeOAuth) StartAuthorization(_ context.Context, r *connect.Request[corev1.StartAuthorizationRequest]) (*connect.Response[corev1.StartAuthorizationResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, r.Msg.GetSessionToken())
	f.mu.Unlock()
	return connect.NewResponse(&corev1.StartAuthorizationResponse{
		Client:      &corev1.OAuthClient{Id: "ocl_1", Name: `<script>alert(1)</script> Agent`},
		RedirectUri: r.Msg.GetRequest().GetRedirectUri(), Resource: "https://mcp.example.test/mcp", UserEmail: "u@example.org",
		Organizations: []*corev1.ConsentOrganization{
			{OrgId: "org_a", Name: "Acme", Role: "owner", GrantableScopes: []string{"dns:read", "x:custom"}},
			{OrgId: "org_b", Role: "marketer", GrantableScopes: []string{"dns:read"}},
		},
	}), nil
}

func (f *fakeOAuth) Authorize(_ context.Context, r *connect.Request[corev1.AuthorizeRequest]) (*connect.Response[corev1.AuthorizeResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.last = r.Msg
	f.mu.Unlock()
	return connect.NewResponse(&corev1.AuthorizeResponse{Code: "concord_oac_x", RedirectUri: r.Msg.GetRequest().GetRedirectUri()}), nil
}

func (f *fakeOAuth) ExchangeToken(_ context.Context, r *connect.Request[corev1.ExchangeTokenRequest]) (*connect.Response[corev1.ExchangeTokenResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ExchangeTokenResponse{
		AccessToken: "concord_oat_a", RefreshToken: "concord_ort_r", ExpiresInSeconds: 3600, Scopes: []string{"dns:read", "usage:read"},
	}), nil
}

func (f *fakeOAuth) RevokeToken(_ context.Context, r *connect.Request[corev1.RevokeTokenRequest]) (*connect.Response[corev1.RevokeTokenResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RevokeTokenResponse{}), nil
}

func (f *fakeOAuth) ListGrants(_ context.Context, r *connect.Request[corev1.ListGrantsRequest]) (*connect.Response[corev1.ListGrantsResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListGrantsResponse{Grants: []*corev1.OAuthGrant{{
		Id: "ogr_1", OrgId: "org_a", ClientId: "ocl_1", ClientName: "Agent", Scopes: []string{"dns:read"},
		Resource: "https://mcp.example.test/mcp", CreateTime: timestamppb.Now(),
	}}}), nil
}

func (f *fakeOAuth) RevokeGrant(_ context.Context, r *connect.Request[corev1.RevokeGrantRequest]) (*connect.Response[corev1.RevokeGrantResponse], error) {
	if err := f.check(r.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RevokeGrantResponse{}), nil
}

func newOAuthAPI(t *testing.T) (*httpapi.API, *fakeOAuth) {
	t.Helper()
	f := &fakeOAuth{}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewOAuthServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	api, err := httpapi.New(httpapi.Options{
		CoreURL: srv.URL, RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000},
		ConsoleToken: consoleToken, ConsoleOrigin: consoleOrigin, OAuth: true,
	})
	require.NoError(t, err)
	return api, f
}

func serve(t *testing.T, h http.Handler, method, target, ct, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if ct != "" {
		r.Header.Set("Content-Type", ct)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const formCT = "application/x-www-form-urlencoded"

func oauthBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out
}

func TestOAuthDisabledByDefault(t *testing.T) {
	t.Parallel()
	api, _ := newConsoleAPI(t)
	w := serve(t, api, http.MethodGet, httpapi.OAuthMetadataPath, "", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	_, err := httpapi.New(httpapi.Options{CoreURL: "http://core.test", OAuth: true})
	require.Error(t, err, "OAuth needs the console")
}

func TestOAuthMetadata(t *testing.T) {
	t.Parallel()
	api, _ := newOAuthAPI(t)
	w := serve(t, api, http.MethodGet, httpapi.OAuthMetadataPath, "", "")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
	m := oauthBody(t, w)
	assert.Equal(t, consoleOrigin, m["issuer"])
	assert.Equal(t, consoleOrigin+"/oauth/token", m["token_endpoint"])
	assert.Equal(t, []any{"S256"}, m["code_challenge_methods_supported"])
	assert.Equal(t, []any{"none"}, m["token_endpoint_auth_methods_supported"])
	assert.Equal(t, true, m["authorization_response_iss_parameter_supported"])

	pre := serve(t, api, http.MethodOptions, httpapi.OAuthTokenPath, "", "", "Origin", "https://app.example")
	assert.Equal(t, http.StatusNoContent, pre.Code)
	assert.Contains(t, pre.Header().Get("Access-Control-Allow-Methods"), "POST")
}

func TestOAuthRegister(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	w := serve(t, api, http.MethodPost, httpapi.OAuthRegisterPath, "application/json",
		`{"client_name":"Agent","redirect_uris":["http://127.0.0.1/cb"],"software_id":"ignored","jwks":{"keys":[]}}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	m := oauthBody(t, w)
	assert.Equal(t, "ocl_1", m["client_id"])
	assert.Equal(t, "none", m["token_endpoint_auth_method"])
	assert.NotZero(t, m["client_id_issued_at"])
	assert.Equal(t, "Bearer "+consoleToken, f.tokens[0], "the adapter calls the core as the console")
	assert.Equal(t, "Agent", f.register.GetClientName())

	for name, tc := range map[string]struct{ ct, body string }{
		"not json":    {"text/plain", `{}`},
		"two objects": {"application/json", `{}{}`},
		"array":       {"application/json", `[]`},
		"too large":   {"application/json", `{"client_name":"` + strings.Repeat("a", 17<<10) + `"}`},
		"broken":      {"application/json", `{"client_name":`},
		"wrong type":  {"application/json", `{"redirect_uris":"http://x"}`},
	} {
		w := serve(t, api, http.MethodPost, httpapi.OAuthRegisterPath, tc.ct, tc.body)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
		assert.Equal(t, "invalid_client_metadata", oauthBody(t, w)["error"], name)
	}

	f.fail(reason.NewError(reason.InvalidArgument, "redirect_uris: not allowed", map[string]string{"oauth_error": "invalid_redirect_uri"}))
	w = serve(t, api, http.MethodPost, httpapi.OAuthRegisterPath, "application/json", `{"redirect_uris":["ftp://x"]}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	m = oauthBody(t, w)
	assert.Equal(t, "invalid_redirect_uri", m["error"])
	assert.Equal(t, "redirect_uris: not allowed", m["error_description"])
}

func TestOAuthTokenAndRevoke(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	form := url.Values{"grant_type": {"authorization_code"}, "client_id": {"ocl_1"}, "code": {"c"}}.Encode()
	w := serve(t, api, http.MethodPost, httpapi.OAuthTokenPath, formCT, form)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	m := oauthBody(t, w)
	assert.Equal(t, "Bearer", m["token_type"])
	assert.Equal(t, "dns:read usage:read", m["scope"])
	assert.InDelta(t, 3600, m["expires_in"], 0)

	w = serve(t, api, http.MethodPost, httpapi.OAuthRevokePath, formCT, url.Values{"client_id": {"ocl_1"}, "token": {"t"}}.Encode())
	assert.Equal(t, http.StatusOK, w.Code)

	for name, tc := range map[string]struct {
		ct, body string
		hdr      []string
		status   int
		code     string
	}{
		"json body":       {"application/json", `{}`, nil, http.StatusBadRequest, "invalid_request"},
		"repeated":        {formCT, "client_id=ocl_1&code=a&code=b", nil, http.StatusBadRequest, "invalid_request"},
		"no client":       {formCT, "grant_type=refresh_token", nil, http.StatusUnauthorized, "invalid_client"},
		"basic auth":      {formCT, "client_id=ocl_1", []string{"Authorization", "Basic b2NsXzE6eA=="}, http.StatusUnauthorized, "invalid_client"},
		"broken encoding": {formCT, "client_id=%zz", nil, http.StatusBadRequest, "invalid_request"},
	} {
		for _, path := range []string{httpapi.OAuthTokenPath, httpapi.OAuthRevokePath} {
			w := serve(t, api, http.MethodPost, path, tc.ct, tc.body, tc.hdr...)
			assert.Equal(t, tc.status, w.Code, name+" "+path)
			assert.Equal(t, tc.code, oauthBody(t, w)["error"], name+" "+path)
		}
	}

	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"invalid grant":  {reason.NewError(reason.InvalidArgument, "the code is not valid", map[string]string{"oauth_error": "invalid_grant"}), http.StatusBadRequest, "invalid_grant"},
		"invalid client": {reason.NewError(reason.Unauthenticated, "unknown client", map[string]string{"oauth_error": "invalid_client"}), http.StatusUnauthorized, "invalid_client"},
		"rate limited":   {reason.NewError(reason.RateLimited, "slow down", map[string]string{"retry_after": "42"}), http.StatusTooManyRequests, "temporarily_unavailable"},
		"unavailable":    {reason.Errorf(reason.Unavailable, "down"), http.StatusServiceUnavailable, "temporarily_unavailable"},
		"internal":       {connect.NewError(connect.CodeInternal, nil), http.StatusInternalServerError, "server_error"},
	} {
		f.fail(tc.err)
		w := serve(t, api, http.MethodPost, httpapi.OAuthTokenPath, formCT, form)
		assert.Equal(t, tc.status, w.Code, name)
		assert.Equal(t, tc.code, oauthBody(t, w)["error"], name)
		if name == "rate limited" {
			assert.Equal(t, "42", w.Header().Get("Retry-After"))
		}
	}
}

func authorizeQuery(state string) url.Values {
	return url.Values{
		"client_id": {"ocl_1"}, "redirect_uri": {"http://127.0.0.1:9999/cb?x=1"}, "response_type": {"code"},
		"code_challenge": {strings.Repeat("A", 43)}, "code_challenge_method": {"S256"}, "scope": {"dns:read"},
		"resource": {"https://mcp.example.test/mcp"}, "state": {state},
	}
}

const testSession = "cses_session-token"

func TestOAuthConsentPage(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	q := authorizeQuery(`"><img src=x>`)
	w := serve(t, api, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+q.Encode(), "", "", "Cookie", httpapi.SessionCookie+"="+testSession)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := w.Body.String()
	assert.NotContains(t, body, "<script>alert(1)</script>", "the client name is untrusted text")
	assert.Contains(t, body, "&lt;script&gt;alert(1)&lt;/script&gt; Agent")
	assert.NotContains(t, body, `"><img src=x>`, "state is escaped")
	assert.Contains(t, body, "127.0.0.1", "the redirect host is shown")
	assert.Contains(t, body, "Acme")
	assert.Contains(t, body, "org_b", "an organization without a name shows its ID")
	assert.Contains(t, body, "Read domains and their DNS status")
	assert.Contains(t, body, "x:custom", "an unknown scope is shown by name")
	assert.Equal(t, "DENY", w.Header().Get("X-Frame-Options"))
	assert.Contains(t, w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'")
	assert.Empty(t, w.Header().Get("Access-Control-Allow-Origin"), "authorization pages never answer CORS")
	assert.Equal(t, []string{testSession}, f.sessions)

	w = serve(t, api, http.MethodGet, httpapi.OAuthAuthorizePath+"?client_id=a&client_id=b", "", "")
	assert.Equal(t, http.StatusBadRequest, w.Code, "repeated parameters are refused")

	long := authorizeQuery(strings.Repeat("s", 1025))
	w = serve(t, api, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+long.Encode(), "", "", "Cookie", httpapi.SessionCookie+"="+testSession)
	require.Equal(t, http.StatusFound, w.Code)
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_request", loc.Query().Get("error"))
	assert.Empty(t, loc.Query().Get("state"), "an oversized state is not echoed")
}

func TestOAuthAuthorizeFailures(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	target := httpapi.OAuthAuthorizePath + "?" + authorizeQuery("s1").Encode()
	cookie := httpapi.SessionCookie + "=" + testSession

	f.fail(reason.Errorf(reason.Unauthenticated, "no session"))
	w := serve(t, api, http.MethodGet, target, "", "")
	require.Equal(t, http.StatusFound, w.Code)
	assert.Equal(t, consoleOrigin+"/login?return_to="+url.QueryEscape(target), w.Header().Get("Location"))

	f.fail(reason.NewError(reason.InvalidArgument, "redirect_uri is not registered for this client", map[string]string{"oauth_error": "invalid_request"}))
	w = serve(t, api, http.MethodGet, target, "", "", "Cookie", cookie)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, w.Header().Get("Location"), "a client or redirect refusal is never redirected")
	assert.Contains(t, w.Body.String(), "redirect_uri is not registered")

	f.fail(reason.NewError(reason.InvalidArgument, "unknown scope", map[string]string{"oauth_error": "invalid_scope", "redirect": "true"}))
	w = serve(t, api, http.MethodGet, target, "", "", "Cookie", cookie)
	require.Equal(t, http.StatusFound, w.Code)
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9999", loc.Host)
	assert.Equal(t, "1", loc.Query().Get("x"), "the redirect URI's own query is kept")
	assert.Equal(t, "invalid_scope", loc.Query().Get("error"))
	assert.Equal(t, "unknown scope", loc.Query().Get("error_description"))
	assert.Equal(t, "s1", loc.Query().Get("state"))
	assert.Equal(t, consoleOrigin, loc.Query().Get("iss"))

	f.fail(reason.NewError(reason.RateLimited, "slow", map[string]string{"retry_after": "60"}))
	w = serve(t, api, http.MethodGet, target, "", "", "Cookie", cookie)
	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "60", w.Header().Get("Retry-After"))

	f.fail(reason.Errorf(reason.Unavailable, "down"))
	w = serve(t, api, http.MethodGet, target, "", "", "Cookie", cookie)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestOAuthConsentDecision(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	cookie := httpapi.SessionCookie + "=" + testSession
	page := serve(t, api, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+authorizeQuery("s1").Encode(), "", "", "Cookie", cookie)
	require.Equal(t, http.StatusOK, page.Code)
	csrf := between(page.Body.String(), `name="csrf" value="`, `"`)
	require.NotEmpty(t, csrf)

	post := func(v url.Values, hdr ...string) *httptest.ResponseRecorder {
		return serve(t, api, http.MethodPost, httpapi.OAuthAuthorizePath, formCT, v.Encode(), hdr...)
	}
	allow := authorizeQuery("s1")
	allow.Set("csrf", csrf)
	allow.Set("decision", "allow")
	allow.Set("org_id", "org_a")
	allow["scope_choice"] = []string{"dns:read", "x:custom"}

	w := post(allow, "Cookie", cookie, "Origin", consoleOrigin)
	require.Equal(t, http.StatusFound, w.Code, w.Body.String())
	loc, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "concord_oac_x", loc.Query().Get("code"))
	assert.Equal(t, "s1", loc.Query().Get("state"))
	assert.Equal(t, consoleOrigin, loc.Query().Get("iss"))
	assert.Equal(t, "org_a", f.last.GetOrgId())
	assert.Equal(t, []string{"dns:read", "x:custom"}, f.last.GetScopes())

	deny := authorizeQuery("s2")
	deny.Set("csrf", csrf)
	deny.Set("decision", "deny")
	w = post(deny, "Cookie", cookie, "Sec-Fetch-Site", "same-origin")
	require.Equal(t, http.StatusFound, w.Code)
	loc, err = url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "access_denied", loc.Query().Get("error"))
	assert.Equal(t, "s2", loc.Query().Get("state"))

	for name, tc := range map[string]struct {
		v      url.Values
		hdr    []string
		status int
	}{
		"cross origin":  {allow, []string{"Cookie", cookie, "Origin", "https://evil.example"}, http.StatusForbidden},
		"no origin":     {allow, []string{"Cookie", cookie}, http.StatusForbidden},
		"no session":    {allow, []string{"Origin", consoleOrigin}, http.StatusForbidden},
		"other session": {allow, []string{"Cookie", httpapi.SessionCookie + "=cses_other", "Origin", consoleOrigin}, http.StatusForbidden},
		"repeated":      {withValues(allow, "org_id", "org_a", "org_b"), []string{"Cookie", cookie, "Origin", consoleOrigin}, http.StatusBadRequest},
	} {
		assert.Equal(t, tc.status, post(tc.v, tc.hdr...).Code, name)
	}

	f.fail(reason.Errorf(reason.Unauthenticated, "session ended"))
	assert.Equal(t, http.StatusUnauthorized, post(allow, "Cookie", cookie, "Origin", consoleOrigin).Code,
		"a POST without a session is not redirected to the login")
	assert.Equal(t, http.StatusUnauthorized, post(deny, "Cookie", cookie, "Origin", consoleOrigin).Code)
}

func withValues(v url.Values, k string, vs ...string) url.Values {
	out := url.Values{}
	for key, val := range v {
		out[key] = val
	}
	out[k] = vs
	return out
}

func between(s, start, end string) string {
	_, after, ok := strings.Cut(s, start)
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(after, end)
	return v
}

func TestOAuthConsoleGrants(t *testing.T) {
	t.Parallel()
	api, f := newOAuthAPI(t)
	b := &browser{t: t, api: api, cookie: testSession}
	w := b.do(http.MethodGet, httpapi.ConsolePrefix+"/oauth/grants", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var out struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Len(t, out.Data, 1)
	assert.Equal(t, "ogr_1", out.Data[0]["id"])
	assert.Equal(t, "Agent", out.Data[0]["client_name"])

	w = b.do(http.MethodDelete, httpapi.ConsolePrefix+"/oauth/grants/ogr_1", "")
	assert.Equal(t, http.StatusForbidden, w.Code, "unsafe console calls need the CSRF header")
	page := serve(t, api, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+authorizeQuery("s").Encode(), "", "", "Cookie", httpapi.SessionCookie+"="+testSession)
	b.csrf = between(page.Body.String(), `name="csrf" value="`, `"`)
	w = b.do(http.MethodDelete, httpapi.ConsolePrefix+"/oauth/grants/ogr_1", "")
	assert.Equal(t, http.StatusNoContent, w.Code, w.Body.String())

	f.fail(reason.Errorf(reason.NotFound, "no such grant"))
	w = b.do(http.MethodDelete, httpapi.ConsolePrefix+"/oauth/grants/ogr_2", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
	w = b.do(http.MethodGet, httpapi.ConsolePrefix+"/oauth/grants", "")
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestIsAllowedRedirectTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		target    string
		isAllowed bool
	}{
		{name: "allows an https URI with a path and query", target: "https://app.example/cb?x=1", isAllowed: true},
		{name: "allows https on a port", target: "https://app.example:8443/cb", isAllowed: true},
		{name: "allows http on 127.0.0.1", target: "http://127.0.0.1:53111/cb", isAllowed: true},
		{name: "allows http on [::1]", target: "http://[::1]:53111/cb", isAllowed: true},
		{name: "allows http on localhost", target: "http://localhost/cb", isAllowed: true},
		{name: "refuses http on a public host", target: "http://app.example/cb", isAllowed: false},
		{name: "refuses a host that only starts like a loopback name", target: "http://localhost.evil.example/cb", isAllowed: false},
		{name: "refuses user info", target: "https://user@app.example/cb", isAllowed: false},
		{name: "refuses a fragment", target: "https://app.example/cb#frag", isAllowed: false},
		{name: "refuses a javascript URI", target: "javascript:alert(1)", isAllowed: false},
		{name: "refuses a data URI", target: "data:text/html,x", isAllowed: false},
		{name: "refuses a custom scheme", target: "myapp://cb", isAllowed: false},
		{name: "refuses a relative path", target: "/cb", isAllowed: false},
		{name: "refuses a scheme-relative URI", target: "//app.example/cb", isAllowed: false},
		{name: "refuses an empty host", target: "https:///cb", isAllowed: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			target, err := url.Parse(tc.target)
			require.NoError(t, err)

			isAllowed := httpapi.IsAllowedRedirectTarget(target)

			assert.Equal(t, tc.isAllowed, isAllowed, tc.target)
		})
	}
}
