package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// The OAuth 2.1 authorization server endpoints of the MCP server
// (docs/MCP_AND_TOOLS.md §6), served with the console on its origin, which
// is the issuer. Like the console, the adapter holds no state: every call
// goes to the core's OAuthService with the console's service token.
//
//	GET  /.well-known/oauth-authorization-server   RFC 8414 metadata
//	POST /oauth/register                            RFC 7591 registration (public clients)
//	GET  /oauth/authorize                           consent screen (console session)
//	POST /oauth/authorize                           consent decision
//	POST /oauth/token                               authorization_code and refresh_token grants
//	POST /oauth/revoke                              RFC 7009 revocation
//
// Registration, token, revocation and metadata are called by clients, some
// of them in browsers: they answer CORS with Access-Control-Allow-Origin *
// and never read cookies. The authorization endpoints are top-level browser
// pages: they read the session cookie, never send CORS headers, may not be
// framed, and the consent form is CSRF-protected like the console API.
// Errors follow RFC 6749 ({"error", "error_description"}), not problem+json.

// OAuth endpoint paths.
const (
	OAuthMetadataPath  = "/.well-known/oauth-authorization-server"
	OAuthRegisterPath  = "/oauth/register"
	OAuthAuthorizePath = "/oauth/authorize"
	OAuthTokenPath     = "/oauth/token" //nolint:gosec // G101: an endpoint path, not a credential
	OAuthRevokePath    = "/oauth/revoke"
)

// maxOAuthState bounds the state parameter echoed to the client.
const maxOAuthState = 1024

// oauthParams are the authorization request parameters, in form order.
var oauthParams = []string{"client_id", "redirect_uri", "response_type", "code_challenge", "code_challenge_method", "scope", "resource", "state"}

func (c *console) oauthRoutes() []route {
	prefix := ConsolePrefix
	return []route{
		{"GET", OAuthMetadataPath, cors(c.oauthMetadata)},
		{"OPTIONS", OAuthMetadataPath, cors(noContent)},
		{"POST", OAuthRegisterPath, cors(c.oauthRegister)},
		{"OPTIONS", OAuthRegisterPath, cors(noContent)},
		{"POST", OAuthTokenPath, cors(c.oauthToken)},
		{"OPTIONS", OAuthTokenPath, cors(noContent)},
		{"POST", OAuthRevokePath, cors(c.oauthRevoke)},
		{"OPTIONS", OAuthRevokePath, cors(noContent)},
		{"GET", OAuthAuthorizePath, c.oauthAuthorizeGet},
		{"POST", OAuthAuthorizePath, c.oauthAuthorizePost},
		{"GET", prefix + "/oauth/grants", c.guard(true, c.listGrants)},
		{"DELETE", prefix + "/oauth/grants/{id}", c.guard(true, c.revokeGrant)},
	}
}

// cors lets browser-based clients call the client endpoints: no
// credentials are involved, so any origin may.
func cors(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
		h.Set("Access-Control-Max-Age", "600")
		h.Set("Cache-Control", "no-store")
		h.Set("Pragma", "no-cache")
		next(w, r)
	}
}

func noContent(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

// oauthMetadataJSON is the RFC 8414 authorization server metadata.
type oauthMetadataJSON struct {
	Issuer                                 string   `json:"issuer"`
	AuthorizationEndpoint                  string   `json:"authorization_endpoint"`
	TokenEndpoint                          string   `json:"token_endpoint"`
	RegistrationEndpoint                   string   `json:"registration_endpoint"`
	RevocationEndpoint                     string   `json:"revocation_endpoint"`
	ResponseTypesSupported                 []string `json:"response_types_supported"`
	ResponseModesSupported                 []string `json:"response_modes_supported"`
	GrantTypesSupported                    []string `json:"grant_types_supported"`
	TokenEndpointAuthMethodsSupported      []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethodsSupported []string `json:"revocation_endpoint_auth_methods_supported"`
	CodeChallengeMethodsSupported          []string `json:"code_challenge_methods_supported"`
	ScopesSupported                        []string `json:"scopes_supported"`
	AuthorizationResponseIssParameter      bool     `json:"authorization_response_iss_parameter_supported"`
	ServiceDocumentation                   string   `json:"service_documentation,omitempty"`
}

func (c *console) oauthMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, r, http.StatusOK, oauthMetadataJSON{
		Issuer:                                 c.origin,
		AuthorizationEndpoint:                  c.origin + OAuthAuthorizePath,
		TokenEndpoint:                          c.origin + OAuthTokenPath,
		RegistrationEndpoint:                   c.origin + OAuthRegisterPath,
		RevocationEndpoint:                     c.origin + OAuthRevokePath,
		ResponseTypesSupported:                 []string{"code"},
		ResponseModesSupported:                 []string{"query"},
		GrantTypesSupported:                    []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:      []string{"none"},
		RevocationEndpointAuthMethodsSupported: []string{"none"},
		CodeChallengeMethodsSupported:          []string{"S256"},
		ScopesSupported:                        oauthScopeOrder,
		AuthorizationResponseIssParameter:      true,
	})
}

// oauthCall calls the OAuthService with the console's service token.
func oauthCall[Req, Resp any](c *console, r *http.Request, msg *Req,
	rpc func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, error) {
	ctx, cancel := context.WithTimeout(r.Context(), c.api.timeout)
	defer cancel()
	req := connect.NewRequest(msg)
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+c.token)
	req.Header().Set(requestIDHeader, requestIDFrom(r.Context()))
	res, err := rpc(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// oauthErrorJSON is an RFC 6749 §5.2 error response.
type oauthErrorJSON struct {
	Error       string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

// writeOAuthError answers a client endpoint with an RFC 6749 error.
func writeOAuthError(w http.ResponseWriter, r *http.Request, status int, code, desc string) {
	if code == "invalid_client" {
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord"`)
	}
	writeJSON(w, r, status, oauthErrorJSON{Error: code, Description: desc})
}

// writeOAuthCoreError maps a core error to an RFC 6749 error response:
// refusals carry their code; limits and outages become
// temporarily_unavailable (429 or 503 with Retry-After); the rest is
// server_error without detail.
func writeOAuthCoreError(w http.ResponseWriter, r *http.Request, err error) {
	reasonCode, metadata, ok := reason.FromError(err)
	var cerr *connect.Error
	desc := ""
	if errors.As(err, &cerr) && ok {
		desc = cerr.Message()
	}
	switch {
	case metadata["oauth_error"] != "":
		status := http.StatusBadRequest
		if metadata["oauth_error"] == "invalid_client" {
			status = http.StatusUnauthorized
		}
		writeOAuthError(w, r, status, metadata["oauth_error"], desc)
	case reasonCode == reason.RateLimited:
		w.Header().Set("Retry-After", retryAfter(metadata))
		writeOAuthError(w, r, http.StatusTooManyRequests, "temporarily_unavailable", "Too many requests; retry later.")
	case reasonCode == reason.Unavailable || connect.CodeOf(err) == connect.CodeUnavailable:
		w.Header().Set("Retry-After", "1")
		writeOAuthError(w, r, http.StatusServiceUnavailable, "temporarily_unavailable", "Retry later.")
	default:
		writeOAuthError(w, r, http.StatusInternalServerError, "server_error", "")
	}
}

func retryAfter(md map[string]string) string {
	if n, err := strconv.Atoi(md["retry_after"]); err == nil && n > 0 {
		return strconv.Itoa(n)
	}
	return "1"
}

// oauthForm parses an application/x-www-form-urlencoded body. Parameters
// sent more than once are refused (RFC 6749 §3.1).
func oauthForm(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(ct), "application/x-www-form-urlencoded") {
		writeOAuthError(w, r, http.StatusBadRequest, "invalid_request", "Content-Type must be application/x-www-form-urlencoded.")
		return nil, false
	}
	if err := r.ParseForm(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeOAuthError(w, r, http.StatusRequestEntityTooLarge, "invalid_request", "The request body is too large.")
			return nil, false
		}
		writeOAuthError(w, r, http.StatusBadRequest, "invalid_request", "The request body is not a valid form.")
		return nil, false
	}
	if p := repeated(r.PostForm); p != "" {
		writeOAuthError(w, r, http.StatusBadRequest, "invalid_request", "Parameter "+p+" is repeated.")
		return nil, false
	}
	return r.PostForm, true
}

// repeated returns the name of a parameter given more than once, other
// than the multi-valued parameters named in multi, quoted so that an empty
// name is reported too.
func repeated(v url.Values, multi ...string) string {
	for k, vs := range v {
		if len(vs) > 1 && !slices.Contains(multi, k) {
			return strconv.Quote(k)
		}
	}
	return ""
}

// clientID reads the public client's client_id. Public clients do not
// authenticate; a client that tries HTTP Basic is told so.
func clientID(w http.ResponseWriter, r *http.Request, f url.Values) (string, bool) {
	if r.Header.Get("Authorization") != "" {
		writeOAuthError(w, r, http.StatusUnauthorized, "invalid_client", "Only public clients are supported: send client_id in the body, without client authentication.")
		return "", false
	}
	id := f.Get("client_id")
	if id == "" {
		writeOAuthError(w, r, http.StatusUnauthorized, "invalid_client", "client_id is required.")
		return "", false
	}
	return id, true
}

// registrationJSON is RFC 7591 client metadata. Unknown metadata is
// ignored, as RFC 7591 §2 requires (the only Concord endpoint that does not
// refuse unknown fields).
type registrationJSON struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// registeredJSON is the RFC 7591 §3.2.1 response.
type registeredJSON struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// maxRegistrationBytes bounds a registration request.
const maxRegistrationBytes = 16 << 10

func (c *console) oauthRegister(w http.ResponseWriter, r *http.Request) {
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(ct), "application/json") {
		writeOAuthError(w, r, http.StatusBadRequest, "invalid_client_metadata", "Content-Type must be application/json.")
		return
	}
	in, err := decodeRegistration(io.LimitReader(r.Body, maxRegistrationBytes+1))
	if err != nil {
		writeOAuthError(w, r, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	res, err := oauthCall(c, r, &corev1.RegisterClientRequest{
		Client: clientInfo(r), ClientName: in.ClientName, RedirectUris: in.RedirectURIs, GrantTypes: in.GrantTypes,
		ResponseTypes: in.ResponseTypes, TokenEndpointAuthMethod: in.TokenEndpointAuthMethod,
	}, c.oauth.RegisterClient)
	if err != nil {
		writeOAuthCoreError(w, r, err)
		return
	}
	cl := res.GetClient()
	out := registeredJSON{
		ClientID: cl.GetId(), ClientName: cl.GetName(), RedirectURIs: cl.GetRedirectUris(),
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "none",
	}
	if t := cl.GetCreateTime(); t != nil {
		out.ClientIDIssuedAt = t.AsTime().Unix()
	}
	writeJSON(w, r, http.StatusCreated, out)
}

// errRegistration is the generic refusal of a malformed registration body.
var errRegistration = errors.New("the body must be one JSON object of client metadata, at most 16 KiB")

// decodeRegistration reads one JSON object of client metadata from body
// (at most maxRegistrationBytes).
func decodeRegistration(body io.Reader) (registrationJSON, error) {
	b, err := io.ReadAll(body)
	if err != nil || len(b) > maxRegistrationBytes {
		return registrationJSON{}, errRegistration
	}
	var in registrationJSON
	dec := json.NewDecoder(strings.NewReader(string(b)))
	if err := dec.Decode(&in); err != nil {
		return registrationJSON{}, errRegistration
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return registrationJSON{}, errRegistration
	}
	return in, nil
}

// tokenJSON is the RFC 6749 §5.1 token response.
type tokenJSON struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func (c *console) oauthToken(w http.ResponseWriter, r *http.Request) {
	form, ok := oauthForm(w, r)
	if !ok {
		return
	}
	id, ok := clientID(w, r, form)
	if !ok {
		return
	}
	res, err := oauthCall(c, r, &corev1.ExchangeTokenRequest{
		Client: clientInfo(r), GrantType: form.Get("grant_type"), ClientId: id, Code: form.Get("code"),
		RedirectUri: form.Get("redirect_uri"), CodeVerifier: form.Get("code_verifier"), RefreshToken: form.Get("refresh_token"),
		Scope: form.Get("scope"), Resource: form.Get("resource"),
	}, c.oauth.ExchangeToken)
	if err != nil {
		writeOAuthCoreError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, tokenJSON{
		AccessToken: res.GetAccessToken(), TokenType: "Bearer", ExpiresIn: res.GetExpiresInSeconds(),
		RefreshToken: res.GetRefreshToken(), Scope: strings.Join(res.GetScopes(), " "),
	})
}

func (c *console) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	f, ok := oauthForm(w, r)
	if !ok {
		return
	}
	id, ok := clientID(w, r, f)
	if !ok {
		return
	}
	if _, err := oauthCall(c, r, &corev1.RevokeTokenRequest{Client: clientInfo(r), ClientId: id, Token: f.Get("token")}, c.oauth.RevokeToken); err != nil {
		writeOAuthCoreError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// authRequest reads the authorization request parameters of v.
func authRequest(v url.Values) *corev1.AuthorizationRequest {
	return &corev1.AuthorizationRequest{
		ClientId: v.Get("client_id"), RedirectUri: v.Get("redirect_uri"), ResponseType: v.Get("response_type"),
		CodeChallenge: v.Get("code_challenge"), CodeChallengeMethod: v.Get("code_challenge_method"),
		Scope: v.Get("scope"), Resource: v.Get("resource"),
	}
}

// pageHeaders protects the authorization pages: never cached, never
// framed (clickjacking), no referrer leaks of the request.
func pageHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// No form-action: the consent form's answer is a redirect to the
	// client, which form-action would block in some browsers.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
}

// sessionCookie returns the console session token of the request, if any.
func sessionCookie(r *http.Request) string {
	if ck, err := r.Cookie(SessionCookie); err == nil {
		return ck.Value
	}
	return ""
}

func (c *console) oauthAuthorizeGet(w http.ResponseWriter, r *http.Request) {
	pageHeaders(w)
	query := r.URL.Query()
	if p := repeated(query); p != "" {
		c.errorPage(w, r, http.StatusBadRequest, "Parameter "+p+" is repeated.")
		return
	}
	res, err := oauthCall(c, r, &corev1.StartAuthorizationRequest{
		Client: clientInfo(r), SessionToken: sessionCookie(r), Request: authRequest(query),
	}, c.oauth.StartAuthorization)
	if err != nil {
		c.authorizeFailed(w, r, query, err)
		return
	}
	if len(query.Get("state")) > maxOAuthState {
		c.redirectError(w, r, res.GetRedirectUri(), "", "invalid_request", "state is too long")
		return
	}
	c.consentPage(w, r, query, res)
}

func (c *console) oauthAuthorizePost(w http.ResponseWriter, r *http.Request) {
	pageHeaders(w)
	if !c.sameOrigin(r) {
		c.errorPage(w, r, http.StatusForbidden, "Cross-site request refused.")
		return
	}
	if err := r.ParseForm(); err != nil {
		c.errorPage(w, r, http.StatusBadRequest, "The form is not valid.")
		return
	}
	form := r.PostForm
	session := sessionCookie(r)
	if p := repeated(form, "scope_choice"); p != "" {
		c.errorPage(w, r, http.StatusBadRequest, "Parameter "+p+" is repeated.")
		return
	}
	if session == "" || !validCSRF(session, form.Get("csrf")) {
		c.errorPage(w, r, http.StatusForbidden, "Your consent form expired or was not sent from this page. Start again from the application.")
		return
	}
	state := form.Get("state")
	if len(state) > maxOAuthState {
		state = ""
	}
	if form.Get("decision") != "allow" {
		// Verify the client and redirect URI before redirecting anything.
		res, err := oauthCall(c, r, &corev1.StartAuthorizationRequest{Client: clientInfo(r), SessionToken: session, Request: authRequest(form)}, c.oauth.StartAuthorization)
		if err != nil {
			c.authorizeFailed(w, r, form, err)
			return
		}
		c.redirectError(w, r, res.GetRedirectUri(), state, "access_denied", "the user denied the request")
		return
	}
	res, err := oauthCall(c, r, &corev1.AuthorizeRequest{
		Client: clientInfo(r), SessionToken: session, Request: authRequest(form), OrgId: form.Get("org_id"), Scopes: form["scope_choice"],
	}, c.oauth.Authorize)
	if err != nil {
		c.authorizeFailed(w, r, form, err)
		return
	}
	c.redirect(w, r, res.GetRedirectUri(), url.Values{"code": {res.GetCode()}}, state)
}

// authorizeFailed answers a failed authorization request: without a
// session the user signs in first; refusals about the client or redirect
// URI are shown here (never redirected, RFC 6749 §4.1.2.1); the rest go
// back to the client.
func (c *console) authorizeFailed(w http.ResponseWriter, r *http.Request, params url.Values, err error) {
	reasonCode, metadata, _ := reason.FromError(err)
	code := metadata["oauth_error"]
	switch {
	case code != "" && metadata["redirect"] == "true":
		var cerr *connect.Error
		desc := ""
		if errors.As(err, &cerr) {
			desc = cerr.Message()
		}
		state := params.Get("state")
		if len(state) > maxOAuthState {
			state = ""
		}
		// The core's verified redirect URI, never the request's.
		c.redirectError(w, r, metadata["redirect_uri"], state, code, desc)
	case code != "":
		var cerr *connect.Error
		msg := "The authorization request is not valid."
		if errors.As(err, &cerr) {
			msg = cerr.Message()
		}
		c.errorPage(w, r, http.StatusBadRequest, msg)
	case reasonCode == reason.Unauthenticated && r.Method == http.MethodGet:
		http.Redirect(w, r, c.origin+"/login?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
	case reasonCode == reason.Unauthenticated:
		c.errorPage(w, r, http.StatusUnauthorized, "Your console session ended. Sign in and start again from the application.")
	case reasonCode == reason.RateLimited:
		w.Header().Set("Retry-After", retryAfter(metadata))
		c.errorPage(w, r, http.StatusTooManyRequests, "Too many authorization requests. Wait a few minutes and try again.")
	default:
		c.errorPage(w, r, http.StatusServiceUnavailable, "The authorization server is temporarily unavailable. Try again later.")
	}
}

// redirect sends the browser to a verified redirect URI with params, state
// and iss (RFC 9207) added to its query.
func (c *console) redirect(w http.ResponseWriter, r *http.Request, redirectURI string, params url.Values, state string) {
	target, err := url.Parse(redirectURI)
	if err != nil || redirectURI == "" || !isAllowedRedirectTarget(target) {
		c.errorPage(w, r, http.StatusBadRequest, "The redirect URI is not valid.")
		return
	}
	q := target.Query()
	for k, vs := range params {
		q[k] = vs
	}
	if state != "" {
		q.Set("state", state)
	}
	q.Set("iss", c.origin)
	target.RawQuery = q.Encode()
	// Only a redirect URI the core matched against the client's
	// registration reaches here (RFC 6749 §4.1.2.1): from its response, or
	// from the core's refusal when it marked it redirectable (never the
	// request's redirect_uri).
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// isAllowedRedirectTarget repeats the core's rules for a redirect URI (an
// absolute https URI, or http on a loopback host; no user info, fragment or
// opaque part) right before the browser is sent there, so a fault in the
// core cannot turn the console into a redirect to any other scheme or host
// form.
func isAllowedRedirectTarget(target *url.URL) bool {
	if target.User != nil || target.Fragment != "" || target.Opaque != "" || target.Hostname() == "" {
		return false
	}
	switch target.Scheme {
	case "https":
		return true
	case "http":
		host := target.Hostname()
		return host == "127.0.0.1" || host == "::1" || host == "localhost"
	default:
		return false
	}
}

func (c *console) redirectError(w http.ResponseWriter, r *http.Request, redirectURI, state, code, desc string) {
	p := url.Values{"error": {code}}
	if desc != "" {
		p.Set("error_description", desc)
	}
	c.redirect(w, r, redirectURI, p, state)
}

// Consent screen.

// scopeText describes the scopes a user may grant, in display order.
var scopeText = map[string]string{
	"mail:search":      "Search your mailbox",
	"mail:read":        "Read messages in your mailbox",
	"mail:draft":       "Write drafts in your mailbox",
	"send:tx":          "Send transactional email for the organization",
	"send:read":        "Read sent messages and their delivery status",
	"template:write":   "Create and edit templates",
	"dns:read":         "Read domains and their DNS status",
	"dns:write":        "Change domains and apply DNS records",
	"analytics:read":   "Read analytics",
	"suppression:read": "Read the suppression list",
	"campaign:draft":   "Draft marketing campaigns (sending needs a person)",
	"usage:read":       "Read usage and quotas",
}

// oauthScopeOrder lists the grantable scopes (scopes_supported).
var oauthScopeOrder = []string{
	"mail:search", "mail:read", "mail:draft", "send:tx", "send:read", "template:write",
	"dns:read", "dns:write", "analytics:read", "suppression:read", "campaign:draft", "usage:read",
}

type consentScope struct{ Name, Text string }

type consentOrg struct {
	ID, Name, Role string
	Scopes         []consentScope
}

type consentData struct {
	ClientName  string
	ClientID    string
	Destination string
	Loopback    bool
	Resource    string
	Email       string
	Orgs        []consentOrg
	Hidden      [][2]string
	CSRF        string
	Action      string
}

// redirectTarget is what the consent screen says the code is sent to: the
// redirect host, or "this device" for a loopback client.
func redirectTarget(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, false
	}
	switch host := u.Hostname(); host {
	case "127.0.0.1", "::1", "localhost":
		return net.JoinHostPort(host, u.Port()), true
	default:
		return u.Host, false
	}
}

func (c *console) consentPage(w http.ResponseWriter, r *http.Request, params url.Values, res *corev1.StartAuthorizationResponse) {
	dest, loopback := redirectTarget(res.GetRedirectUri())
	page := consentData{
		ClientName: res.GetClient().GetName(), ClientID: res.GetClient().GetId(), Destination: dest, Loopback: loopback,
		Resource: res.GetResource(), Email: res.GetUserEmail(), CSRF: csrfToken(sessionCookie(r)), Action: OAuthAuthorizePath,
	}
	for _, o := range res.GetOrganizations() {
		org := consentOrg{ID: o.GetOrgId(), Name: o.GetName(), Role: o.GetRole()}
		if org.Name == "" {
			org.Name = o.GetOrgId()
		}
		for _, s := range o.GetGrantableScopes() {
			text := scopeText[s]
			if text == "" {
				text = s
			}
			org.Scopes = append(org.Scopes, consentScope{Name: s, Text: text})
		}
		page.Orgs = append(page.Orgs, org)
	}
	for _, k := range oauthParams {
		if v := params.Get(k); v != "" {
			page.Hidden = append(page.Hidden, [2]string{k, v})
		}
	}
	writePage(w, http.StatusOK, consentTemplate, page)
}

func (c *console) errorPage(w http.ResponseWriter, _ *http.Request, status int, msg string) {
	writePage(w, status, errorTemplate, msg)
}

// writePage renders t; a template failure is a plain 500.
func writePage(w http.ResponseWriter, status int, t *template.Template, data any) {
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	writeBody(w, buf.Bytes())
}

const oauthPageStyle = `<style>
body{font:15px/1.5 system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem;color:#1b1b1f}
h1{font-size:1.3rem}.warn{background:#fff6e0;border:1px solid #e8c66a;padding:.75rem;border-radius:6px}
fieldset{border:1px solid #ccc;border-radius:6px;margin:1rem 0}code{word-break:break-all}
button{font:inherit;padding:.4rem 1rem;margin-right:.5rem}</style>`

var consentTemplate = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Authorize an application · Concord</title>` + oauthPageStyle + `</head><body>
<h1>An application wants to use Concord as you</h1>
<p>The application calls itself <strong>“{{.ClientName}}”</strong>. Concord does not verify this name:
anyone can register an application with any name.</p>
<p class="warn">If you allow it, access is sent to
{{if .Loopback}}<strong>an application on this device</strong> (<code>{{.Destination}}</code>){{else}}<strong><code>{{.Destination}}</code></strong>{{end}}.
Continue only if you started this from that application just now.</p>
<p>Signed in as <strong>{{.Email}}</strong>. The access is for <code>{{.Resource}}</code> and can be revoked at any time in the console.</p>
{{if not .Orgs}}<p>None of your organizations allows the permissions this application asks for.</p>{{end}}
{{range .Orgs}}<form method="post" action="{{$.Action}}">
<fieldset><legend>Organization <strong>{{.Name}}</strong> (your role: {{.Role}})</legend>
{{range .Scopes}}<label><input type="checkbox" name="scope_choice" value="{{.Name}}" checked> {{.Text}} <code>{{.Name}}</code></label><br>
{{end}}</fieldset>
{{range $.Hidden}}<input type="hidden" name="{{index . 0}}" value="{{index . 1}}">
{{end}}<input type="hidden" name="org_id" value="{{.ID}}"><input type="hidden" name="csrf" value="{{$.CSRF}}">
<button type="submit" name="decision" value="allow">Allow for {{.Name}}</button>
</form>{{end}}
<form method="post" action="{{.Action}}">
{{range .Hidden}}<input type="hidden" name="{{index . 0}}" value="{{index . 1}}">
{{end}}<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="deny">Deny</button>
</form>
</body></html>
`))

var errorTemplate = template.Must(template.New("error").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Authorization failed · Concord</title>` + oauthPageStyle + `</head><body>
<h1>This authorization request cannot continue</h1>
<p>{{.}}</p>
</body></html>
`))

// Console: the user's consents.

type grantJSON struct {
	ID         string     `json:"id"`
	OrgID      string     `json:"org_id"`
	ClientID   string     `json:"client_id"`
	ClientName string     `json:"client_name"`
	Scopes     []string   `json:"scopes"`
	Resource   string     `json:"resource"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func (c *console) listGrants(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.ListGrantsRequest{SessionToken: sessionFrom(r.Context())}, c.oauth.ListGrants)
	if !ok {
		return
	}
	out := make([]grantJSON, 0, len(res.GetGrants()))
	for _, g := range res.GetGrants() {
		out = append(out, grantJSON{
			ID: g.GetId(), OrgID: g.GetOrgId(), ClientID: g.GetClientId(), ClientName: g.GetClientName(),
			Scopes: g.GetScopes(), Resource: g.GetResource(),
			CreatedAt: ts(g.GetCreateTime()), ExpiresAt: ts(g.GetExpireTime()), LastUsedAt: ts(g.GetLastUseTime()),
		})
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": out})
}

func (c *console) revokeGrant(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.RevokeGrantRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), GrantId: id}, c.oauth.RevokeGrant); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
