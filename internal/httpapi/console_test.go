package httpapi_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	consoleToken  = "console-service-token-0123456789abcdef"
	consoleOrigin = "https://console.example.test"
	userPassword  = "correct horse battery"
)

// fakeIdentity is a minimal IdentityService: one account, sessions as
// counters, and a record of what the adapter forwarded.
type fakeIdentity struct {
	corev1connect.UnimplementedIdentityServiceHandler
	mu       sync.Mutex
	n        int
	live     map[string]bool
	auth     []string
	clients  []*corev1.ClientInfo
	mfa      bool
	loggedIn []string
	// seen is the last request of each passkey call, by RPC name.
	seen map[string]any
}

func (f *fakeIdentity) record(h http.Header, c *corev1.ClientInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, h.Get("Authorization"))
	f.clients = append(f.clients, c)
}

func (f *fakeIdentity) issue() *corev1.IssuedSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	tok := "cses_" + strings.Repeat("x", 10) + string(rune('a'+f.n))
	f.live[tok] = true
	return &corev1.IssuedSession{Token: tok, Session: &corev1.Session{
		Id: "ses_" + string(rune('a'+f.n)), ExpireTime: timestamppb.New(time.Now().Add(time.Hour)),
	}}
}

func (f *fakeIdentity) check(tok string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live[tok] {
		return reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return nil
}

func (f *fakeIdentity) SignUp(_ context.Context, r *connect.Request[corev1.SignUpRequest]) (*connect.Response[corev1.SignUpResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	if len(r.Msg.GetPassword()) < 12 {
		return nil, reason.NewError(reason.InvalidArgument, "invalid password: must be 12 to 128 characters", map[string]string{"field": "password"})
	}
	return connect.NewResponse(&corev1.SignUpResponse{}), nil
}

func (f *fakeIdentity) ResendVerification(_ context.Context, r *connect.Request[corev1.ResendVerificationRequest]) (*connect.Response[corev1.ResendVerificationResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	return connect.NewResponse(&corev1.ResendVerificationResponse{}), nil
}

func (f *fakeIdentity) VerifyEmail(_ context.Context, r *connect.Request[corev1.VerifyEmailRequest]) (*connect.Response[corev1.VerifyEmailResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	if r.Msg.GetToken() != "cver_good" {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return connect.NewResponse(&corev1.VerifyEmailResponse{}), nil
}

func (f *fakeIdentity) Login(_ context.Context, r *connect.Request[corev1.LoginRequest]) (*connect.Response[corev1.LoginResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	if r.Msg.GetEmail() != "a@example.com" || r.Msg.GetPassword() != userPassword {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	if f.mfa {
		return connect.NewResponse(&corev1.LoginResponse{MfaToken: "cmfa_x"}), nil
	}
	return connect.NewResponse(&corev1.LoginResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) LoginMFA(_ context.Context, r *connect.Request[corev1.LoginMFARequest]) (*connect.Response[corev1.LoginMFAResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	if r.Msg.GetCode() != "123456" {
		return nil, reason.Errorf(reason.Unauthenticated, "missing, invalid or revoked credential")
	}
	return connect.NewResponse(&corev1.LoginMFAResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) Logout(_ context.Context, r *connect.Request[corev1.LogoutRequest]) (*connect.Response[corev1.LogoutResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loggedIn = append(f.loggedIn, r.Msg.GetSessionToken())
	delete(f.live, r.Msg.GetSessionToken())
	return connect.NewResponse(&corev1.LogoutResponse{}), nil
}

func (f *fakeIdentity) GetSession(_ context.Context, r *connect.Request[corev1.GetSessionRequest]) (*connect.Response[corev1.GetSessionResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetSessionResponse{
		User:        &corev1.User{Id: "usr_1", Email: "a@example.com", EmailVerified: true},
		Session:     &corev1.Session{Id: "ses_1"},
		Memberships: []*corev1.Membership{{OrgId: "org_1", UserId: "usr_1", Role: "owner"}},
	}), nil
}

func (f *fakeIdentity) ListSessions(_ context.Context, r *connect.Request[corev1.ListSessionsRequest]) (*connect.Response[corev1.ListSessionsResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListSessionsResponse{
		Sessions: []*corev1.Session{{Id: "ses_1"}, {Id: "ses_2"}}, CurrentSessionId: "ses_1",
	}), nil
}

func (f *fakeIdentity) RevokeSession(_ context.Context, r *connect.Request[corev1.RevokeSessionRequest]) (*connect.Response[corev1.RevokeSessionResponse], error) {
	return connect.NewResponse(&corev1.RevokeSessionResponse{}), f.check(r.Msg.GetSessionToken())
}

func (f *fakeIdentity) ChangePassword(_ context.Context, r *connect.Request[corev1.ChangePasswordRequest]) (*connect.Response[corev1.ChangePasswordResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ChangePasswordResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) EraseAccount(_ context.Context, r *connect.Request[corev1.EraseAccountRequest]) (*connect.Response[corev1.EraseAccountResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	if r.Msg.GetConfirmEmail() == "" || r.Msg.GetCurrentPassword() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, nil)
	}
	return connect.NewResponse(&corev1.EraseAccountResponse{}), nil
}

func (f *fakeIdentity) RequestPasswordReset(_ context.Context, r *connect.Request[corev1.RequestPasswordResetRequest]) (*connect.Response[corev1.RequestPasswordResetResponse], error) {
	f.record(r.Header(), r.Msg.GetClient())
	return connect.NewResponse(&corev1.RequestPasswordResetResponse{}), nil
}

func (f *fakeIdentity) CompletePasswordReset(_ context.Context, _ *connect.Request[corev1.CompletePasswordResetRequest]) (*connect.Response[corev1.CompletePasswordResetResponse], error) {
	return connect.NewResponse(&corev1.CompletePasswordResetResponse{}), nil
}

func (f *fakeIdentity) EnrollTOTP(_ context.Context, r *connect.Request[corev1.EnrollTOTPRequest]) (*connect.Response[corev1.EnrollTOTPResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.EnrollTOTPResponse{Secret: "ABC", Uri: "otpauth://totp/x"}), nil
}

func (f *fakeIdentity) ConfirmTOTP(_ context.Context, r *connect.Request[corev1.ConfirmTOTPRequest]) (*connect.Response[corev1.ConfirmTOTPResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ConfirmTOTPResponse{RecoveryCodes: []string{"abcde-fghjk"}, Session: f.issue()}), nil
}

func (f *fakeIdentity) DisableTOTP(_ context.Context, r *connect.Request[corev1.DisableTOTPRequest]) (*connect.Response[corev1.DisableTOTPResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DisableTOTPResponse{Session: f.issue()}), nil
}

func (f *fakeIdentity) CreateOrganization(_ context.Context, r *connect.Request[corev1.CreateOrganizationRequest]) (*connect.Response[corev1.CreateOrganizationResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateOrganizationResponse{
		Slug: r.Msg.GetSlug(), Name: r.Msg.GetName(), Membership: &corev1.Membership{OrgId: "org_2", UserId: "usr_1", Role: "owner"},
	}), nil
}

func (f *fakeIdentity) ListMemberships(_ context.Context, r *connect.Request[corev1.ListMembershipsRequest]) (*connect.Response[corev1.ListMembershipsResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMembershipsResponse{Memberships: []*corev1.Membership{{OrgId: "org_1", Role: "owner"}}}), nil
}

func (f *fakeIdentity) ListMembers(_ context.Context, r *connect.Request[corev1.ListMembersRequest]) (*connect.Response[corev1.ListMembersResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	if r.Msg.GetOrgId() != "org_1" {
		return nil, reason.Errorf(reason.NotFound, "not found")
	}
	return connect.NewResponse(&corev1.ListMembersResponse{
		Members: []*corev1.Membership{{OrgId: "org_1", UserId: "usr_1", Role: "owner"}}, Page: &corev1.PageResponse{NextPageToken: "next"},
	}), nil
}

func (f *fakeIdentity) UpdateMemberRole(_ context.Context, r *connect.Request[corev1.UpdateMemberRoleRequest]) (*connect.Response[corev1.UpdateMemberRoleResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateMemberRoleResponse{Membership: &corev1.Membership{
		OrgId: r.Msg.GetOrgId(), UserId: r.Msg.GetUserId(), Role: r.Msg.GetRole(),
	}}), nil
}

func (f *fakeIdentity) RemoveMember(_ context.Context, r *connect.Request[corev1.RemoveMemberRequest]) (*connect.Response[corev1.RemoveMemberResponse], error) {
	return connect.NewResponse(&corev1.RemoveMemberResponse{}), f.check(r.Msg.GetSessionToken())
}

func (f *fakeIdentity) CreateInvitation(_ context.Context, r *connect.Request[corev1.CreateInvitationRequest]) (*connect.Response[corev1.CreateInvitationResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateInvitationResponse{Invitation: &corev1.Invitation{
		Id: "inv_1", OrgId: r.Msg.GetOrgId(), Email: r.Msg.GetEmail(), Role: r.Msg.GetRole(),
	}}), nil
}

func (f *fakeIdentity) ListInvitations(_ context.Context, r *connect.Request[corev1.ListInvitationsRequest]) (*connect.Response[corev1.ListInvitationsResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListInvitationsResponse{Invitations: []*corev1.Invitation{{Id: "inv_1"}}}), nil
}

func (f *fakeIdentity) RevokeInvitation(_ context.Context, r *connect.Request[corev1.RevokeInvitationRequest]) (*connect.Response[corev1.RevokeInvitationResponse], error) {
	return connect.NewResponse(&corev1.RevokeInvitationResponse{}), f.check(r.Msg.GetSessionToken())
}

func (f *fakeIdentity) AcceptInvitation(_ context.Context, r *connect.Request[corev1.AcceptInvitationRequest]) (*connect.Response[corev1.AcceptInvitationResponse], error) {
	if err := f.check(r.Msg.GetSessionToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.AcceptInvitationResponse{Membership: &corev1.Membership{OrgId: "org_3", Role: "developer"}}), nil
}

func newConsoleAPI(t *testing.T, mutate ...func(*httpapi.Options)) (*httpapi.API, *fakeIdentity) {
	t.Helper()
	identity := &fakeIdentity{live: map[string]bool{}}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewIdentityServiceHandler(identity))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	opts := httpapi.Options{
		CoreURL: srv.URL, RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000},
		ConsoleToken: consoleToken, ConsoleOrigin: consoleOrigin,
	}
	for _, m := range mutate {
		m(&opts)
	}
	api, err := httpapi.New(opts)
	require.NoError(t, err)
	return api, identity
}

// browser sends console requests the way the console does.
type browser struct {
	t      *testing.T
	api    http.Handler
	cookie string
	csrf   string
}

func (b *browser) do(method, path, body string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	b.t.Helper()
	req := httptest.NewRequestWithContext(b.t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", consoleOrigin)
	if b.cookie != "" {
		req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: b.cookie})
	}
	if b.csrf != "" {
		req.Header.Set(httpapi.CSRFHeader, b.csrf)
	}
	for _, m := range mutate {
		m(req)
	}
	rec := httptest.NewRecorder()
	b.api.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == httpapi.SessionCookie {
			b.cookie = c.Value
		}
	}
	var out map[string]any
	if json.Unmarshal(rec.Body.Bytes(), &out) == nil {
		if v, ok := out["csrf_token"].(string); ok {
			b.csrf = v
		}
	}
	return rec
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	var last *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == httpapi.SessionCookie {
			last = c
		}
	}
	require.NotNil(t, last, "a session cookie was set")
	return last
}

func TestConsoleOptions(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]httpapi.Options{
		"short token": {CoreURL: "http://core", ConsoleToken: "short", ConsoleOrigin: consoleOrigin},
		"no origin":   {CoreURL: "http://core", ConsoleToken: consoleToken},
		"path origin": {CoreURL: "http://core", ConsoleToken: consoleToken, ConsoleOrigin: consoleOrigin + "/app"},
		"bad scheme":  {CoreURL: "http://core", ConsoleToken: consoleToken, ConsoleOrigin: "ftp://x"},
	} {
		_, err := httpapi.New(o)
		require.Error(t, err, name)
	}
	api, err := httpapi.New(httpapi.Options{CoreURL: "http://core"})
	require.NoError(t, err)
	for _, r := range api.Routes() {
		assert.NotContains(t, r, httpapi.ConsolePrefix, "the console is off without a token")
	}
}

func TestConsoleLoginSetsAHardenedCookie(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	rec := client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	c := sessionCookie(t, rec)
	assert.True(t, strings.HasPrefix(c.Name, "__Host-"))
	assert.True(t, c.HttpOnly)
	assert.True(t, c.Secure)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, "/", c.Path)
	assert.Empty(t, c.Domain, "__Host- cookies carry no Domain")
	assert.Positive(t, c.MaxAge)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"), "no CORS")
	assert.NotContains(t, rec.Body.String(), c.Value, "the token is only in the cookie")

	identity.mu.Lock()
	assert.Equal(t, "Bearer "+consoleToken, identity.auth[len(identity.auth)-1], "the core is called with the console token")
	assert.Equal(t, "192.0.2.1", identity.clients[len(identity.clients)-1].GetIp())
	identity.mu.Unlock()

	rec = client.do("GET", "/console/v1/session", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"csrf_token"`)
	assert.Contains(t, rec.Body.String(), `"email":"a@example.com"`)
}

func TestConsoleLoginFailureIsGeneric(t *testing.T) {
	t.Parallel()
	api, _ := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	wrong := client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"wrong password!!"}`)
	unknown := client.do("POST", "/console/v1/login", `{"email":"nobody@example.com","password":"`+userPassword+`"}`)
	assert.Equal(t, http.StatusUnauthorized, wrong.Code)
	var p1, p2 map[string]any
	require.NoError(t, json.Unmarshal(wrong.Body.Bytes(), &p1))
	require.NoError(t, json.Unmarshal(unknown.Body.Bytes(), &p2))
	delete(p1, "request_id")
	delete(p2, "request_id")
	assert.Equal(t, p1, p2, "an unknown address and a wrong password look the same")
	assert.Equal(t, "application/problem+json", wrong.Header().Get("Content-Type"))

	for _, path := range []string{"/console/v1/signup", "/console/v1/password-reset", "/console/v1/verify-email/resend"} {
		body := `{"email":"nobody@example.com"}`
		if strings.HasSuffix(path, "signup") {
			body = `{"email":"nobody@example.com","password":"` + userPassword + `"}`
		}
		rec := client.do("POST", path, body)
		assert.Equal(t, http.StatusAccepted, rec.Code, path)
	}
	rec := client.do("POST", "/console/v1/signup", `{"email":"x@example.com","password":"short"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.NotContains(t, rec.Body.String(), "short\"", "the password is not echoed")
}

func TestConsoleSessionFixation(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	attacker := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, attacker.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
	planted := attacker.cookie

	victim := &browser{t: t, api: api, cookie: planted}
	rec := victim.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotEqual(t, planted, victim.cookie, "login issues a new session")
	identity.mu.Lock()
	assert.Contains(t, identity.loggedIn, planted, "the presented session is ended")
	identity.mu.Unlock()
	attacker.csrf = ""
	assert.Equal(t, http.StatusUnauthorized, attacker.do("GET", "/console/v1/session", "").Code)
	// The 401 clears the dead cookie.
	assert.Empty(t, attacker.cookie)
}

func TestConsoleCSRF(t *testing.T) {
	t.Parallel()
	api, _ := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	login := `{"email":"a@example.com","password":"` + userPassword + `"}`

	// Unsafe requests from another origin, or without any origin signal.
	rec := client.do("POST", "/console/v1/login", login, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") })
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = client.do("POST", "/console/v1/login", login, func(r *http.Request) { r.Header.Del("Origin") })
	assert.Equal(t, http.StatusForbidden, rec.Code, "no Origin and no Sec-Fetch-Site")
	rec = client.do("POST", "/console/v1/login", login, func(r *http.Request) {
		r.Header.Del("Origin")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	rec = client.do("POST", "/console/v1/login", login, func(r *http.Request) {
		r.Header.Del("Origin")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	})
	require.Equal(t, http.StatusOK, rec.Code)

	// Session requests need the CSRF token as well.
	good := client.csrf
	client.csrf = ""
	rec = client.do("POST", "/console/v1/orgs", `{"slug":"acme","name":"Acme"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code, "missing CSRF token")
	client.csrf = "forged"
	rec = client.do("POST", "/console/v1/orgs", `{"slug":"acme","name":"Acme"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code, "wrong CSRF token")
	client.csrf = good
	rec = client.do("POST", "/console/v1/orgs", `{"slug":"acme","name":"Acme"}`)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// The token is the HMAC of the session token.
	m := hmac.New(sha256.New, []byte(client.cookie))
	m.Write([]byte("concord-csrf-v1"))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(m.Sum(nil)), good)

	// Safe requests need neither (but still the cookie).
	client.csrf = ""
	assert.Equal(t, http.StatusOK, client.do("GET", "/console/v1/memberships", "", func(r *http.Request) { r.Header.Del("Origin") }).Code)
	client.cookie = ""
	assert.Equal(t, http.StatusUnauthorized, client.do("GET", "/console/v1/memberships", "").Code)
}

func TestConsoleEndpoints(t *testing.T) {
	t.Parallel()
	api, identity := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)

	steps := []struct {
		method, path, body string
		want               int
		contains           string
	}{
		{"POST", "/console/v1/verify-email", `{"token":"cver_good"}`, http.StatusNoContent, ""},
		{"POST", "/console/v1/verify-email", `{"token":"bad"}`, http.StatusUnauthorized, ""},
		{"GET", "/console/v1/sessions", "", http.StatusOK, `"current":true`},
		{"DELETE", "/console/v1/sessions/ses_2", "", http.StatusNoContent, ""},
		{"GET", "/console/v1/memberships", "", http.StatusOK, `"org_1"`},
		{"GET", "/console/v1/orgs/org_1/members?limit=10", "", http.StatusOK, `"next_cursor":"next"`},
		{"GET", "/console/v1/orgs/org_9/members", "", http.StatusNotFound, ""},
		{"GET", "/console/v1/orgs/org_1/members?limit=0", "", http.StatusBadRequest, ""},
		{"PATCH", "/console/v1/orgs/org_1/members/usr_2", `{"role":"admin"}`, http.StatusOK, `"role":"admin"`},
		{"DELETE", "/console/v1/orgs/org_1/members/usr_2", "", http.StatusNoContent, ""},
		{"POST", "/console/v1/orgs/org_1/invitations", `{"email":"b@example.com","role":"developer"}`, http.StatusCreated, `"inv_1"`},
		{"GET", "/console/v1/orgs/org_1/invitations", "", http.StatusOK, `"inv_1"`},
		{"DELETE", "/console/v1/orgs/org_1/invitations/inv_1", "", http.StatusNoContent, ""},
		{"POST", "/console/v1/invitations/accept", `{"token":"cinv_x"}`, http.StatusOK, `"org_3"`},
		{"POST", "/console/v1/totp/enroll", `{"password":"x"}`, http.StatusOK, `"otpauth_uri"`},
		{"POST", "/console/v1/totp/confirm", `{"code":"123456"}`, http.StatusOK, `"recovery_codes"`},
		{"POST", "/console/v1/totp/disable", `{"password":"x","code":"123456"}`, http.StatusOK, `"csrf_token"`},
		{"POST", "/console/v1/password", `{"current_password":"a","new_password":"b"}`, http.StatusOK, `"csrf_token"`},
		{"POST", "/console/v1/password-reset/complete", `{"token":"crst_x","new_password":"b"}`, http.StatusNoContent, ""},
		{"POST", "/console/v1/orgs", `{"slug":"acme","nope":1}`, http.StatusBadRequest, ""},
	}
	for _, s := range steps {
		before := client.cookie
		rec := client.do(s.method, s.path, s.body)
		require.Equal(t, s.want, rec.Code, "%s %s: %s", s.method, s.path, rec.Body.String())
		if s.contains != "" {
			assert.Contains(t, rec.Body.String(), s.contains, s.path)
		}
		if strings.Contains(s.path, "/totp/confirm") || strings.Contains(s.path, "/password") && !strings.Contains(s.path, "reset") {
			assert.NotEqual(t, before, client.cookie, "%s rotates the session", s.path)
		}
		if strings.Contains(s.path, "reset/complete") {
			assert.Empty(t, client.cookie, "a reset signs this browser out")
			require.Equal(t, http.StatusOK, client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)
		}
	}

	// MFA login.
	identity.mu.Lock()
	identity.mfa = true
	identity.mu.Unlock()
	m := &browser{t: t, api: api}
	rec := m.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"mfa_required":true`)
	assert.Empty(t, m.cookie, "no session before the second step")
	assert.Equal(t, http.StatusUnauthorized, m.do("POST", "/console/v1/login/mfa", `{"mfa_token":"cmfa_x","code":"000000"}`).Code)
	require.Equal(t, http.StatusOK, m.do("POST", "/console/v1/login/mfa", `{"mfa_token":"cmfa_x","code":"123456"}`).Code)
	assert.NotEmpty(t, m.cookie)

	// Logout clears the cookie.
	rec = m.do("POST", "/console/v1/logout", "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Negative(t, sessionCookie(t, rec).MaxAge)
}

func TestConsoleEraseAccountSignsTheBrowserOut(t *testing.T) {
	t.Parallel()
	api, _ := newConsoleAPI(t)
	client := &browser{t: t, api: api}
	require.Equal(t, http.StatusOK, client.do("POST", "/console/v1/login", `{"email":"a@example.com","password":"`+userPassword+`"}`).Code)

	require.Equal(t, http.StatusBadRequest, client.do("POST", "/console/v1/account/erase", `{}`).Code)
	require.NotEmpty(t, client.cookie, "a refused erasure keeps the session")

	rec := client.do("POST", "/console/v1/account/erase", `{"confirm_email":"a@example.com","current_password":"x"}`)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Empty(t, client.cookie)
}
