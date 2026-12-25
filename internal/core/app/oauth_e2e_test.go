package app_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
)

const (
	oauthConsoleOrigin = "http://console.test"
	oauthRedirect      = "http://127.0.0.1/callback"
)

// oauthWorld is the core, concord-api (issuer) and concord-mcp (protected
// resource) wired in-process, with a signed-in console user who owns the
// seed organization.
type oauthWorld struct {
	api       http.Handler
	mcpURL    string
	mcpClient *http.Client // the MCP test server's own client, never the default
	resource  string
	session   string
	orgID     string
	// mcpClock drives the resource's principal cache.
	mcpClock *clock.Manual
}

// afterResourceCache lets the resource's principal cache expire: the core
// forgets a revoked token at once, the resource within tools.AuthCacheTTL.
func (w *oauthWorld) afterResourceCache() { w.mcpClock.Advance(tools.AuthCacheTTL + time.Second) }

func newOAuthWorld(t *testing.T) *oauthWorld {
	t.Helper()
	// The MCP server's address is fixed before the core is configured, so
	// the core can name it as its protected resource.
	mcpMux := http.NewServeMux()
	mcpSrv := httptest.NewUnstartedServer(mcpMux)
	mcpURL := "http://" + mcpSrv.Listener.Addr().String()
	resource := mcpURL + "/mcp"

	cfg := memoryConfig()
	cfg.ConsoleToken = consoleToken
	cfg.OAuthResources = resource
	drivers, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, drivers.Close(t.Context())) })
	core, err := app.Wire(cfg, drivers, logging.New(io.Discard, logging.Options{}))
	require.NoError(t, err)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	coreSrv := httptest.NewServer(core.Handler)
	t.Cleanup(coreSrv.Close)

	creds := corev1connect.NewCredentialServiceClient(coreSrv.Client(), coreSrv.URL)
	auth, err := creds.Authenticate(t.Context(), bearer(&corev1.AuthenticateRequest{}))
	require.NoError(t, err)
	orgID := auth.Msg.GetPrincipal().GetOrgId()

	now := time.Now()
	uid := model.NewUserID(mustUUID(t, now))
	require.NoError(t, drivers.Identity.CreateUser(t.Context(), model.User{
		ID: uid, Email: "owner@example.org", EmailVerifiedAt: now, CreatedAt: now,
		// Organizations require a second factor by default.
		TOTPSealed: []byte("sealed"), TOTPEnabledAt: now,
	}))
	require.NoError(t, drivers.Identity.AddMembership(t.Context(), model.Membership{
		OrgID: model.OrgID(orgID), UserID: uid, Role: model.RoleOwner, CreatedAt: now,
	}))
	tok, hash, err := identity.NewToken(identity.KindSession, rand.Reader)
	require.NoError(t, err)
	require.NoError(t, drivers.Identity.CreateSession(t.Context(), model.Session{
		ID: model.NewSessionID(mustUUID(t, now)), UserID: uid, TokenHash: hash, CreatedAt: now, LastSeenAt: now, MFAAt: now,
		IdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(time.Hour),
	}))

	api, err := httpapi.New(httpapi.Options{
		CoreURL: coreSrv.URL, HTTPClient: coreSrv.Client(), ConsoleToken: consoleToken,
		ConsoleOrigin: oauthConsoleOrigin, OAuth: true,
	})
	require.NoError(t, err)

	tc := tools.NewCore(coreSrv.Client(), coreSrv.URL)
	reg, err := tools.NewDefaultRegistry(tc)
	require.NoError(t, err)
	inv := tools.NewInvoker(reg, tc.Audit, tools.InvokerOptions{})
	mcpClock := clock.NewManual(now)
	s, err := mcpserver.New(mcpserver.Config{PublicURL: mcpURL, AuthorizationServers: []string{oauthConsoleOrigin}},
		inv, tools.NewResourceAuthenticator(tc.Credentials, mcpClock, resource), nil)
	require.NoError(t, err)
	s.Mount(mcpMux)
	mcpSrv.Start()
	t.Cleanup(mcpSrv.Close)
	return &oauthWorld{api: api, mcpURL: mcpURL, mcpClient: mcpSrv.Client(), resource: resource, session: tok, orgID: orgID, mcpClock: mcpClock}
}

func mustUUID(t *testing.T, now time.Time) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(now, rand.Reader)
	require.NoError(t, err)
	return u
}

// call serves one request on concord-api.
func (w *oauthWorld) call(t *testing.T, method, target string, body io.Reader, hdr map[string]string) *http.Response {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, target, body)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	w.api.ServeHTTP(rec, r)
	return rec.Result()
}

func (w *oauthWorld) form(t *testing.T, path string, v url.Values) (int, map[string]any) {
	t.Helper()
	resp := w.call(t, http.MethodPost, path, strings.NewReader(v.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	defer resp.Body.Close()
	out := map[string]any{}
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	if len(b) > 0 {
		require.NoError(t, json.Unmarshal(b, &out), string(b))
	}
	return resp.StatusCode, out
}

func (w *oauthWorld) cookie() string { return httpapi.SessionCookie + "=" + w.session }

func (w *oauthWorld) register(t *testing.T) string {
	t.Helper()
	resp := w.call(t, http.MethodPost, httpapi.OAuthRegisterPath,
		strings.NewReader(`{"client_name":"Test Agent","redirect_uris":["`+oauthRedirect+`"],"token_endpoint_auth_method":"none","logo_uri":"ignored"}`),
		map[string]string{"Content-Type": "application/json"})
	defer resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&reg))
	require.True(t, strings.HasPrefix(reg.ClientID, "ocl_"), reg.ClientID)
	return reg.ClientID
}

func pkce(t *testing.T) (verifier, challenge string) {
	t.Helper()
	b := make([]byte, 32)
	_, err := rand.Read(b)
	require.NoError(t, err)
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (w *oauthWorld) authParams(client, challenge, redirect string) url.Values {
	return url.Values{
		"client_id": {client}, "redirect_uri": {redirect}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
		"scope": {"dns:read"}, "resource": {w.resource}, "state": {"st-123"},
	}
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// consent shows the consent page and allows it for the seed organization,
// returning the redirect.
func (w *oauthWorld) consent(t *testing.T, params url.Values) *url.URL {
	t.Helper()
	page := w.call(t, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+params.Encode(), nil, map[string]string{"Cookie": w.cookie()})
	body, err := io.ReadAll(page.Body)
	require.NoError(t, err)
	require.NoError(t, page.Body.Close())
	require.Equal(t, http.StatusOK, page.StatusCode, string(body))
	assert.Contains(t, string(body), "Test Agent", "the consent page names the client")
	assert.Contains(t, string(body), "127.0.0.1", "and the redirect host")
	assert.Equal(t, "DENY", page.Header.Get("X-Frame-Options"))
	m := csrfField.FindStringSubmatch(string(body))
	require.Len(t, m, 2)

	post := url.Values{"csrf": {m[1]}, "decision": {"allow"}, "org_id": {w.orgID}, "scope_choice": {"dns:read"}}
	for k, v := range params {
		post[k] = v
	}
	resp := w.call(t, http.MethodPost, httpapi.OAuthAuthorizePath, strings.NewReader(post.Encode()), map[string]string{
		"Cookie": w.cookie(), "Origin": oauthConsoleOrigin, "Content-Type": "application/x-www-form-urlencoded",
	})
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusFound, resp.StatusCode)
	loc, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	return loc
}

type authTransport struct {
	token string
	base  http.RoundTripper
}

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	return a.base.RoundTrip(r)
}

func (w *oauthWorld) mcpSession(t *testing.T, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	cs, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: w.mcpURL + "/mcp", HTTPClient: &http.Client{Transport: authTransport{token: token, base: w.mcpClient.Transport}},
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = cs.Close() })
	}
	return cs, err
}

func (w *oauthWorld) mcpStatus(t *testing.T, token string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.mcpURL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := w.mcpClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

// TestOAuthEndToEnd walks an MCP client through the whole authorization:
// discovery, registration, consent, code exchange, an MCP tool call,
// refresh with rotation, refresh token reuse (which revokes the family),
// a second grant revoked through RFC 7009 and the console.
func TestOAuthEndToEnd(t *testing.T) {
	t.Parallel()
	world := newOAuthWorld(t)

	// Discovery: the resource names the issuer, the issuer its endpoints.
	resp, err := http.Get(world.mcpURL + "/.well-known/oauth-protected-resource/mcp") //nolint:noctx // test
	require.NoError(t, err)
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&prm))
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, world.resource, prm.Resource)
	assert.Equal(t, []string{oauthConsoleOrigin}, prm.AuthorizationServers)
	md := world.call(t, http.MethodGet, httpapi.OAuthMetadataPath, nil, nil)
	var asm map[string]any
	require.NoError(t, json.NewDecoder(md.Body).Decode(&asm))
	require.NoError(t, md.Body.Close())
	assert.Equal(t, oauthConsoleOrigin, asm["issuer"])
	assert.Equal(t, []any{"S256"}, asm["code_challenge_methods_supported"])

	client := world.register(t)
	verifier, challenge := pkce(t)
	// RFC 8252: a loopback redirect matches on any port.
	redirect := "http://127.0.0.1:53111/callback"
	loc := world.consent(t, world.authParams(client, challenge, redirect))
	assert.Equal(t, "127.0.0.1:53111", loc.Host)
	assert.Equal(t, "st-123", loc.Query().Get("state"))
	assert.Equal(t, oauthConsoleOrigin, loc.Query().Get("iss"))
	code := loc.Query().Get("code")
	require.NotEmpty(t, code)

	exchange := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {world.resource},
	}
	status, tok := world.form(t, httpapi.OAuthTokenPath, exchange)
	require.Equal(t, http.StatusOK, status, tok)
	assert.Equal(t, "Bearer", tok["token_type"])
	assert.Equal(t, "dns:read", tok["scope"])
	assert.InDelta(t, 3600, tok["expires_in"], 1)
	access, _ := tok["access_token"].(string)
	refresh, _ := tok["refresh_token"].(string)
	require.True(t, strings.HasPrefix(access, "concord_oat_"))
	require.True(t, strings.HasPrefix(refresh, "concord_ort_"))

	status, again := world.form(t, httpapi.OAuthTokenPath, exchange)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", again["error"], "a code is single use")
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, access), "reusing the code revoked its grant")

	// A fresh authorization; this time it is used.
	verifier, challenge = pkce(t)
	code = world.consent(t, world.authParams(client, challenge, oauthRedirect)).Query().Get("code")
	exchange = url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {oauthRedirect}, "code_verifier": {verifier}, "resource": {world.resource},
	}
	status, tok = world.form(t, httpapi.OAuthTokenPath, exchange)
	require.Equal(t, http.StatusOK, status, tok)
	access, _ = tok["access_token"].(string)
	refresh, _ = tok["refresh_token"].(string)

	cs, err := world.mcpSession(t, access)
	require.NoError(t, err)
	list, err := cs.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := make([]string, 0, len(list.Tools))
	for _, tl := range list.Tools {
		names = append(names, tl.Name)
	}
	assert.ElementsMatch(t, []string{"domains.get", "domains.get_dns_plan", "domains.verify_dns"}, names, "the token sees only its scopes")
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "domains.get_dns_plan", Arguments: map[string]any{"domain": "acme.test"}})
	require.NoError(t, err)
	assert.False(t, res.IsError, "the tool runs in the consented organization")

	// Scope escalation on refresh is refused.
	status, esc := world.form(t, httpapi.OAuthTokenPath, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}, "scope": {"dns:read send:email"},
	})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_scope", esc["error"])

	status, rot := world.form(t, httpapi.OAuthTokenPath, url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}})
	require.Equal(t, http.StatusOK, status, rot)
	access2, _ := rot["access_token"].(string)
	refresh2, _ := rot["refresh_token"].(string)
	assert.NotEqual(t, refresh, refresh2, "refresh tokens rotate")
	assert.Equal(t, http.StatusOK, world.mcpStatus(t, access2))

	// Reusing the old refresh token revokes the whole family.
	status, reuse := world.form(t, httpapi.OAuthTokenPath, url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", reuse["error"])
	world.afterResourceCache()
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, access2), "the family's access token is revoked")
	status, _ = world.form(t, httpapi.OAuthTokenPath, url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh2}})
	assert.Equal(t, http.StatusBadRequest, status, "and so is its newest refresh token")

	// RFC 7009 revocation of a third grant.
	verifier, challenge = pkce(t)
	code = world.consent(t, world.authParams(client, challenge, oauthRedirect)).Query().Get("code")
	exchange["code"], exchange["code_verifier"] = []string{code}, []string{verifier}
	status, tok = world.form(t, httpapi.OAuthTokenPath, exchange)
	require.Equal(t, http.StatusOK, status, tok)
	access, _ = tok["access_token"].(string)
	refresh, _ = tok["refresh_token"].(string)
	assert.Equal(t, http.StatusOK, world.mcpStatus(t, access))
	status, _ = world.form(t, httpapi.OAuthRevokePath, url.Values{"client_id": {client}, "token": {refresh}})
	assert.Equal(t, http.StatusOK, status)
	world.afterResourceCache()
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, access), "revoking the refresh token ends the grant")
	status, _ = world.form(t, httpapi.OAuthRevokePath, url.Values{"client_id": {client}, "token": {"concord_ort_unknown"}})
	assert.Equal(t, http.StatusOK, status, "unknown tokens are not an error (RFC 7009)")

	// The console lists live grants and revokes them.
	verifier, challenge = pkce(t)
	code = world.consent(t, world.authParams(client, challenge, oauthRedirect)).Query().Get("code")
	exchange["code"], exchange["code_verifier"] = []string{code}, []string{verifier}
	status, tok = world.form(t, httpapi.OAuthTokenPath, exchange)
	require.Equal(t, http.StatusOK, status, tok)
	access, _ = tok["access_token"].(string)
	lr := world.call(t, http.MethodGet, httpapi.ConsolePrefix+"/oauth/grants", nil, map[string]string{"Cookie": world.cookie()})
	var grants struct {
		Data []struct {
			ID         string   `json:"id"`
			ClientName string   `json:"client_name"`
			Scopes     []string `json:"scopes"`
		} `json:"data"`
	}
	require.Equal(t, http.StatusOK, lr.StatusCode)
	require.NoError(t, json.NewDecoder(lr.Body).Decode(&grants))
	require.NoError(t, lr.Body.Close())
	require.Len(t, grants.Data, 1, "only the live grant is listed")
	assert.Equal(t, "Test Agent", grants.Data[0].ClientName)
	csrf := world.csrf(t, client)
	del := world.call(t, http.MethodDelete, httpapi.ConsolePrefix+"/oauth/grants/"+grants.Data[0].ID, nil, map[string]string{
		"Cookie": world.cookie(), "Origin": oauthConsoleOrigin, httpapi.CSRFHeader: csrf,
	})
	require.NoError(t, del.Body.Close())
	assert.Equal(t, http.StatusNoContent, del.StatusCode)
	world.afterResourceCache()
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, access), "a grant revoked in the console stops working")
}

// csrf reads the session's CSRF token from a consent page.
func (w *oauthWorld) csrf(t *testing.T, client string) string {
	t.Helper()
	_, challenge := pkce(t)
	page := w.call(t, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+w.authParams(client, challenge, oauthRedirect).Encode(), nil,
		map[string]string{"Cookie": w.cookie()})
	body, err := io.ReadAll(page.Body)
	require.NoError(t, err)
	require.NoError(t, page.Body.Close())
	m := csrfField.FindStringSubmatch(string(body))
	require.Len(t, m, 2)
	return m[1]
}

// TestOAuthEndToEndRefusals covers the attacks the flow must stop: a
// redirect URI that was not registered, a wrong PKCE verifier, a code
// exchanged for another resource, consent without the CSRF token or from
// another origin, and an access token presented to another resource.
func TestOAuthEndToEndRefusals(t *testing.T) {
	t.Parallel()
	world := newOAuthWorld(t)
	client := world.register(t)

	// An unregistered redirect URI is shown to the user, never followed.
	_, challenge := pkce(t)
	bad := world.call(t, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+world.authParams(client, challenge, "https://evil.example/cb").Encode(), nil,
		map[string]string{"Cookie": world.cookie()})
	require.NoError(t, bad.Body.Close())
	assert.Equal(t, http.StatusBadRequest, bad.StatusCode)
	assert.Empty(t, bad.Header.Get("Location"))

	// Without a session the user signs in first.
	anon := world.call(t, http.MethodGet, httpapi.OAuthAuthorizePath+"?"+world.authParams(client, challenge, oauthRedirect).Encode(), nil, nil)
	require.NoError(t, anon.Body.Close())
	assert.Equal(t, http.StatusFound, anon.StatusCode)
	assert.True(t, strings.HasPrefix(anon.Header.Get("Location"), oauthConsoleOrigin+"/login?return_to="))

	// Consent without CSRF or from another origin is refused.
	post := world.authParams(client, challenge, oauthRedirect)
	post.Set("decision", "allow")
	post.Set("org_id", world.orgID)
	for name, hdr := range map[string]map[string]string{
		"no csrf":      {"Cookie": world.cookie(), "Origin": oauthConsoleOrigin},
		"cross origin": {"Cookie": world.cookie(), "Origin": "https://evil.example"},
	} {
		hdr["Content-Type"] = "application/x-www-form-urlencoded"
		r := world.call(t, http.MethodPost, httpapi.OAuthAuthorizePath, strings.NewReader(post.Encode()), hdr)
		require.NoError(t, r.Body.Close())
		assert.Equal(t, http.StatusForbidden, r.StatusCode, name)
	}

	// A wrong verifier fails and burns the code's grant.
	verifier, challenge := pkce(t)
	code := world.consent(t, world.authParams(client, challenge, oauthRedirect)).Query().Get("code")
	status, out := world.form(t, httpapi.OAuthTokenPath, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {oauthRedirect}, "code_verifier": {verifier + "x"}, "resource": {world.resource},
	})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", out["error"])

	// A code exchanged for another resource fails.
	verifier, challenge = pkce(t)
	code = world.consent(t, world.authParams(client, challenge, oauthRedirect)).Query().Get("code")
	status, _ = world.form(t, httpapi.OAuthTokenPath, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client}, "code": {code},
		"redirect_uri": {oauthRedirect}, "code_verifier": {verifier}, "resource": {"https://other.example/mcp"},
	})
	assert.Equal(t, http.StatusBadRequest, status)

	// A key-shaped or refresh token is not an access token at /mcp.
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, "concord_ort_"+strings.Repeat("a", 43)))
	assert.Equal(t, http.StatusUnauthorized, world.mcpStatus(t, "concord_oat_"+strings.Repeat("a", 43)))
}
