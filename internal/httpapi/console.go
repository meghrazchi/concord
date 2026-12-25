package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// The console BFF (docs/API.md §9): JSON endpoints under ConsolePrefix for
// the web console, authenticated by an opaque session cookie instead of an
// API key. The adapter holds no identity state: every call goes to the
// core's IdentityService with the console's service token
// (CONCORD_CONSOLE_TOKEN) and the session token from the cookie.
//
// Browser protections:
//   - The session cookie is __Host- prefixed, HttpOnly, Secure and
//     SameSite=Lax, so scripts cannot read it and it is bound to this host.
//   - Every unsafe request (POST, PATCH, DELETE) must come from the console
//     origin: an Origin header equal to ConsoleOrigin or, when a browser
//     sends none, Sec-Fetch-Site: same-origin. Requests with a session must
//     also carry X-CSRF-Token, an HMAC of the session token the console
//     reads from GET /console/v1/session (double-submit, never stored).
//   - No CORS headers are ever sent, and responses are not cacheable.
//   - Login always issues a new session (and ends one presented in the
//     request), so a planted cookie cannot be fixed on a victim.

// ConsolePrefix is where the console endpoints are served.
const ConsolePrefix = "/console/v1"

// SessionCookie is the console session cookie.
const SessionCookie = "__Host-concord_session"

// CSRFHeader carries the CSRF token on unsafe console requests.
const CSRFHeader = "X-CSRF-Token"

// maxConsoleUserAgent bounds the User-Agent forwarded to the core.
const maxConsoleUserAgent = 256

type console struct {
	api    *API
	client corev1connect.IdentityServiceClient
	// orgs is the OrganizationService client.
	orgs corev1connect.OrganizationServiceClient
	// oauth is the OAuthService client; nil when OAuth is off.
	oauth  corev1connect.OAuthServiceClient
	token  string
	origin string
	now    func() time.Time
}

func newConsole(a *API, hc connect.HTTPClient, base, token, origin string, now func() time.Time) (*console, error) {
	if len(token) < 32 {
		return nil, errors.New("httpapi: ConsoleToken must be at least 32 bytes")
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return nil, errors.New("httpapi: ConsoleOrigin must be an origin such as https://console.example.com")
	}
	return &console{
		api: a, client: corev1connect.NewIdentityServiceClient(hc, base), orgs: corev1connect.NewOrganizationServiceClient(hc, base), token: token,
		origin: u.Scheme + "://" + u.Host, now: now,
	}, nil
}

func (c *console) routes() []route {
	prefix := ConsolePrefix
	return []route{
		{"POST", prefix + "/signup", c.guard(false, c.signUp)},
		{"POST", prefix + "/verify-email", c.guard(false, c.verifyEmail)},
		{"POST", prefix + "/verify-email/resend", c.guard(false, c.resendVerification)},
		{"POST", prefix + "/login", c.guard(false, c.login)},
		{"POST", prefix + "/login/mfa", c.guard(false, c.loginMFA)},
		{"POST", prefix + "/login/passkey/begin", c.guard(false, c.beginPasskeyLogin)},
		{"POST", prefix + "/login/passkey/finish", c.guard(false, c.finishPasskeyLogin)},
		{"POST", prefix + "/logout", c.guard(true, c.logout)},
		{"POST", prefix + "/password-reset", c.guard(false, c.requestReset)},
		{"POST", prefix + "/password-reset/complete", c.guard(false, c.completeReset)},
		{"GET", prefix + "/session", c.guard(true, c.session)},
		{"GET", prefix + "/sessions", c.guard(true, c.listSessions)},
		{"DELETE", prefix + "/sessions/{id}", c.guard(true, c.revokeSession)},
		{"POST", prefix + "/password", c.guard(true, c.changePassword)},
		{"POST", prefix + "/account/erase", c.guard(true, c.eraseAccount)},
		{"POST", prefix + "/totp/enroll", c.guard(true, c.enrollTOTP)},
		{"POST", prefix + "/totp/confirm", c.guard(true, c.confirmTOTP)},
		{"POST", prefix + "/totp/disable", c.guard(true, c.disableTOTP)},
		{"GET", prefix + "/passkeys", c.guard(true, c.listPasskeys)},
		{"POST", prefix + "/passkeys/register/begin", c.guard(true, c.beginPasskeyRegistration)},
		{"POST", prefix + "/passkeys/register/finish", c.guard(true, c.finishPasskeyRegistration)},
		{"POST", prefix + "/passkeys/{id}/remove", c.guard(true, c.removePasskey)},
		{"POST", prefix + "/orgs", c.guard(true, c.createOrg)},
		{"GET", prefix + "/memberships", c.guard(true, c.listMemberships)},
		{"GET", prefix + "/orgs/{org}", c.guard(true, c.getOrg)},
		{"PATCH", prefix + "/orgs/{org}", c.guard(true, c.updateOrg)},
		{"DELETE", prefix + "/orgs/{org}", c.guard(true, c.deleteOrg)},
		{"GET", prefix + "/orgs/{org}/members", c.guard(true, c.listMembers)},
		{"PATCH", prefix + "/orgs/{org}/members/{user}", c.guard(true, c.updateMember)},
		{"DELETE", prefix + "/orgs/{org}/members/{user}", c.guard(true, c.removeMember)},
		{"POST", prefix + "/orgs/{org}/invitations", c.guard(true, c.createInvitation)},
		{"GET", prefix + "/orgs/{org}/invitations", c.guard(true, c.listInvitations)},
		{"DELETE", prefix + "/orgs/{org}/invitations/{id}", c.guard(true, c.revokeInvitation)},
		{"POST", prefix + "/invitations/accept", c.guard(true, c.acceptInvitation)},
	}
}

type sessionKey struct{}

// sessionFrom returns the session token guard stored in the context.
func sessionFrom(ctx context.Context) string {
	if s, ok := ctx.Value(sessionKey{}).(string); ok {
		return s
	}
	return ""
}

// guard applies the console's browser protections. With needSession, a
// missing cookie is 401 and unsafe methods need a valid X-CSRF-Token.
func (c *console) guard(needSession bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Vary", "Cookie")
		unsafe := r.Method != http.MethodGet && r.Method != http.MethodHead
		if unsafe && !c.sameOrigin(r) {
			writeProblem(w, r, http.StatusForbidden, reason.UnauthorizedScope, "Cross-site request refused.", "", 0)
			return
		}
		tok := ""
		if ck, err := r.Cookie(SessionCookie); err == nil && needSession {
			tok = ck.Value
		}
		if needSession {
			if tok == "" {
				writeProblem(w, r, 0, reason.Unauthenticated, "Sign in to the console.", "", 0)
				return
			}
			if unsafe && !validCSRF(tok, r.Header.Get(CSRFHeader)) {
				writeProblem(w, r, http.StatusForbidden, reason.UnauthorizedScope, "Missing or invalid "+CSRFHeader+".", "", 0)
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, tok)))
	}
}

// sameOrigin reports whether an unsafe request comes from the console's
// origin: Origin when the browser sends it, else Sec-Fetch-Site. A request
// with neither (not a browser) is refused too.
func (c *console) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		return subtle.ConstantTimeCompare([]byte(o), []byte(c.origin)) == 1
	}
	return r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

// csrfToken derives the CSRF token of a session token. It is not stored:
// only a script on the console origin can read it (from GET session), and a
// cross-site attacker can neither read the cookie nor compute the HMAC.
func csrfToken(session string) string {
	m := hmac.New(sha256.New, []byte(session))
	m.Write([]byte("concord-csrf-v1"))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func validCSRF(session, got string) bool {
	return got != "" && hmac.Equal([]byte(csrfToken(session)), []byte(got))
}

// setSession sets the session cookie until the session's absolute expiry.
func (c *console) setSession(w http.ResponseWriter, s *corev1.IssuedSession) {
	maxAge := 0
	if exp := s.GetSession().GetExpireTime(); exp != nil {
		maxAge = max(1, int(exp.AsTime().Sub(c.now()).Seconds()))
	}
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: s.GetToken(), Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

func clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// clientInfo describes the browser for the core's limits and audit trail.
// The address is the one clientAddress resolved: the TCP peer, or the
// client behind a trusted proxy (Options.TrustedProxies).
func clientInfo(r *http.Request) *corev1.ClientInfo {
	ua := r.UserAgent()
	if len(ua) > maxConsoleUserAgent {
		ua = strings.ToValidUTF8(ua[:maxConsoleUserAgent], "")
	}
	return &corev1.ClientInfo{Ip: remoteHost(r), UserAgent: ua, RequestId: requestIDFrom(r.Context())}
}

// consoleCall calls the core with the console's service token. A 401 from
// the core on a session call clears the cookie.
func consoleCall[Req, Resp any](c *console, w http.ResponseWriter, r *http.Request, msg *Req,
	rpc func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), c.api.timeout)
	defer cancel()
	req := connect.NewRequest(msg)
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+c.token)
	req.Header().Set(requestIDHeader, requestIDFrom(r.Context()))
	res, err := rpc(ctx, req)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnauthenticated && sessionFrom(r.Context()) != "" {
			clearSession(w)
		}
		writeCoreError(w, r, err)
		return nil, false
	}
	return res.Msg, true
}

func ts(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	v := t.AsTime().UTC()
	return &v
}

// JSON shapes.

type consoleSessionJSON struct {
	ID         string     `json:"id"`
	IP         string     `json:"ip,omitempty"`
	UserAgent  string     `json:"user_agent,omitempty"`
	MFA        bool       `json:"mfa"`
	CreatedAt  *time.Time `json:"created_at,omitempty"`
	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Current    bool       `json:"current,omitempty"`
}

func sessionJSON(s *corev1.Session) consoleSessionJSON {
	return consoleSessionJSON{
		ID: s.GetId(), IP: s.GetIp(), UserAgent: s.GetUserAgent(), MFA: s.GetMfa(),
		CreatedAt: ts(s.GetCreateTime()), LastSeenAt: ts(s.GetLastSeenTime()), ExpiresAt: ts(s.GetExpireTime()),
	}
}

type membershipJSON struct {
	OrgID     string     `json:"org_id"`
	UserID    string     `json:"user_id"`
	Email     string     `json:"email,omitempty"`
	Role      string     `json:"role"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

func membershipsJSON(ms []*corev1.Membership) []membershipJSON {
	out := make([]membershipJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, membershipJSON{OrgID: m.GetOrgId(), UserID: m.GetUserId(), Email: m.GetEmail(), Role: m.GetRole(), CreatedAt: ts(m.GetCreateTime())})
	}
	return out
}

type invitationJSON struct {
	ID        string     `json:"id"`
	OrgID     string     `json:"org_id"`
	Email     string     `json:"email"`
	Role      string     `json:"role"`
	InvitedBy string     `json:"invited_by"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func invitationJSONOf(i *corev1.Invitation) invitationJSON {
	return invitationJSON{
		ID: i.GetId(), OrgID: i.GetOrgId(), Email: i.GetEmail(), Role: i.GetRole(), InvitedBy: i.GetInvitedBy(),
		CreatedAt: ts(i.GetCreateTime()), ExpiresAt: ts(i.GetExpireTime()),
	}
}

type credentialsBody struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type emailBody struct {
	Email string `json:"email"`
}

type tokenBody struct {
	Token string `json:"token"`
}

// Handlers.

func (c *console) signUp(w http.ResponseWriter, r *http.Request) {
	var b credentialsBody
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.SignUpRequest{Client: clientInfo(r), Email: b.Email, Password: b.Password}, c.client.SignUp); !ok {
		return
	}
	// The same answer whether or not the address already has an account.
	writeJSON(w, r, http.StatusAccepted, map[string]string{"status": "check your inbox"})
}

func (c *console) resendVerification(w http.ResponseWriter, r *http.Request) {
	var b emailBody
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.ResendVerificationRequest{Client: clientInfo(r), Email: b.Email}, c.client.ResendVerification); !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, map[string]string{"status": "check your inbox"})
}

func (c *console) verifyEmail(w http.ResponseWriter, r *http.Request) {
	var b tokenBody
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.VerifyEmailRequest{Client: clientInfo(r), Token: b.Token}, c.client.VerifyEmail); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// endPresented ends a session presented with a login request, so a cookie
// planted before login never survives it (session fixation).
func (c *console) endPresented(w http.ResponseWriter, r *http.Request) {
	ck, err := r.Cookie(SessionCookie)
	if err != nil || ck.Value == "" {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), c.api.timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.LogoutRequest{Client: clientInfo(r), SessionToken: ck.Value})
	req.Header().Set(authn.AuthorizationHeader, "Bearer "+c.token)
	if _, err := c.client.Logout(ctx, req); err != nil {
		// Best effort: the session may already be gone; the cookie goes
		// either way and login issues a new one.
		clearSession(w)
		return
	}
	clearSession(w)
}

func (c *console) login(w http.ResponseWriter, r *http.Request) {
	var b credentialsBody
	if !decodeJSON(w, r, &b) {
		return
	}
	c.endPresented(w, r)
	res, ok := consoleCall(c, w, r, &corev1.LoginRequest{Client: clientInfo(r), Email: b.Email, Password: b.Password}, c.client.Login)
	if !ok {
		return
	}
	if res.GetSession() == nil {
		writeJSON(w, r, http.StatusOK, map[string]any{
			"mfa_required": true, "mfa_token": res.GetMfaToken(),
			"totp_available": res.GetTotpAvailable(), "passkey_available": res.GetPasskeyAvailable(),
		})
		return
	}
	c.setSession(w, res.GetSession())
	writeJSON(w, r, http.StatusOK, map[string]any{"mfa_required": false, "csrf_token": csrfToken(res.GetSession().GetToken())})
}

func (c *console) loginMFA(w http.ResponseWriter, r *http.Request) {
	var b struct {
		MFAToken     string `json:"mfa_token"`
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	c.endPresented(w, r)
	res, ok := consoleCall(c, w, r, &corev1.LoginMFARequest{
		Client: clientInfo(r), MfaToken: b.MFAToken, Code: b.Code, RecoveryCode: b.RecoveryCode,
	}, c.client.LoginMFA)
	if !ok {
		return
	}
	c.setSession(w, res.GetSession())
	writeJSON(w, r, http.StatusOK, map[string]any{"csrf_token": csrfToken(res.GetSession().GetToken())})
}

func (c *console) logout(w http.ResponseWriter, r *http.Request) {
	if _, ok := consoleCall(c, w, r, &corev1.LogoutRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context())}, c.client.Logout); !ok {
		return
	}
	clearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) requestReset(w http.ResponseWriter, r *http.Request) {
	var b emailBody
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.RequestPasswordResetRequest{Client: clientInfo(r), Email: b.Email}, c.client.RequestPasswordReset); !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, map[string]string{"status": "check your inbox"})
}

func (c *console) completeReset(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Token       string `json:"token"`
		NewPassword string `json:"new_password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.CompletePasswordResetRequest{Client: clientInfo(r), Token: b.Token, NewPassword: b.NewPassword}, c.client.CompletePasswordReset); !ok {
		return
	}
	clearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) session(w http.ResponseWriter, r *http.Request) {
	tok := sessionFrom(r.Context())
	res, ok := consoleCall(c, w, r, &corev1.GetSessionRequest{SessionToken: tok}, c.client.GetSession)
	if !ok {
		return
	}
	u := res.GetUser()
	writeJSON(w, r, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id": u.GetId(), "email": u.GetEmail(), "email_verified": u.GetEmailVerified(),
			"totp_enabled": u.GetTotpEnabled(), "passkey_enabled": u.GetPasskeyEnabled(), "created_at": ts(u.GetCreateTime()),
		},
		"session":     sessionJSON(res.GetSession()),
		"memberships": membershipsJSON(res.GetMemberships()),
		"csrf_token":  csrfToken(tok),
	})
}

func (c *console) listSessions(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.ListSessionsRequest{SessionToken: sessionFrom(r.Context())}, c.client.ListSessions)
	if !ok {
		return
	}
	out := make([]consoleSessionJSON, 0, len(res.GetSessions()))
	for _, s := range res.GetSessions() {
		j := sessionJSON(s)
		j.Current = s.GetId() == res.GetCurrentSessionId()
		out = append(out, j)
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": out})
}

func (c *console) revokeSession(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.RevokeSessionRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), SessionId: id}, c.client.RevokeSession); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// rotated sets the replacement session a privilege change returned.
func (c *console) rotated(w http.ResponseWriter, r *http.Request, s *corev1.IssuedSession, extra map[string]any) {
	c.setSession(w, s)
	if extra == nil {
		extra = map[string]any{}
	}
	extra["csrf_token"] = csrfToken(s.GetToken())
	writeJSON(w, r, http.StatusOK, extra)
}

func (c *console) changePassword(w http.ResponseWriter, r *http.Request) {
	var b struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.ChangePasswordRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), CurrentPassword: b.CurrentPassword, NewPassword: b.NewPassword,
	}, c.client.ChangePassword)
	if !ok {
		return
	}
	c.rotated(w, r, res.GetSession(), nil)
}

// eraseAccount erases the signed-in user's account after they repeat their
// address and password, and clears the session cookie.
func (c *console) eraseAccount(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ConfirmEmail    string `json:"confirm_email"`
		CurrentPassword string `json:"current_password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	if _, ok := consoleCall(c, w, r, &corev1.EraseAccountRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), ConfirmEmail: b.ConfirmEmail, CurrentPassword: b.CurrentPassword,
	}, c.client.EraseAccount); !ok {
		return
	}
	clearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) enrollTOTP(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.EnrollTOTPRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Password: b.Password}, c.client.EnrollTOTP)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]string{"secret": res.GetSecret(), "otpauth_uri": res.GetUri()})
}

func (c *console) confirmTOTP(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.ConfirmTOTPRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Code: b.Code}, c.client.ConfirmTOTP)
	if !ok {
		return
	}
	c.rotated(w, r, res.GetSession(), map[string]any{"recovery_codes": res.GetRecoveryCodes()})
}

func (c *console) disableTOTP(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Password     string `json:"password"`
		Code         string `json:"code"`
		RecoveryCode string `json:"recovery_code"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.DisableTOTPRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Password: b.Password, Code: b.Code, RecoveryCode: b.RecoveryCode,
	}, c.client.DisableTOTP)
	if !ok {
		return
	}
	c.rotated(w, r, res.GetSession(), nil)
}

func (c *console) createOrg(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.CreateOrganizationRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Slug: b.Slug, Name: b.Name}, c.client.CreateOrganization)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, map[string]any{
		"slug": res.GetSlug(), "name": res.GetName(), "membership": membershipsJSON([]*corev1.Membership{res.GetMembership()})[0],
	})
}

func (c *console) listMemberships(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.ListMembershipsRequest{SessionToken: sessionFrom(r.Context())}, c.client.ListMemberships)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": membershipsJSON(res.GetMemberships())})
}

func (c *console) listMembers(w http.ResponseWriter, r *http.Request) {
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.ListMembersRequest{
		SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, c.client.ListMembers)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": membershipsJSON(res.GetMembers()), "next_cursor": res.GetPage().GetNextPageToken()})
}

func (c *console) updateMember(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Role string `json:"role"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.UpdateMemberRoleRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"), UserId: r.PathValue("user"), Role: b.Role,
	}, c.client.UpdateMemberRole)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, membershipsJSON([]*corev1.Membership{res.GetMembership()})[0])
}

func (c *console) removeMember(w http.ResponseWriter, r *http.Request) {
	if _, ok := consoleCall(c, w, r, &corev1.RemoveMemberRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"), UserId: r.PathValue("user"),
	}, c.client.RemoveMember); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) createInvitation(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.CreateInvitationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"), Email: b.Email, Role: b.Role,
	}, c.client.CreateInvitation)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, invitationJSONOf(res.GetInvitation()))
}

func (c *console) listInvitations(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.ListInvitationsRequest{SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org")}, c.client.ListInvitations)
	if !ok {
		return
	}
	out := make([]invitationJSON, 0, len(res.GetInvitations()))
	for _, i := range res.GetInvitations() {
		out = append(out, invitationJSONOf(i))
	}
	writeJSON(w, r, http.StatusOK, map[string]any{"data": out})
}

func (c *console) revokeInvitation(w http.ResponseWriter, r *http.Request) {
	if _, ok := consoleCall(c, w, r, &corev1.RevokeInvitationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"), InvitationId: r.PathValue("id"),
	}, c.client.RevokeInvitation); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	var b tokenBody
	if !decodeJSON(w, r, &b) {
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.AcceptInvitationRequest{Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), Token: b.Token}, c.client.AcceptInvitation)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, membershipsJSON([]*corev1.Membership{res.GetMembership()})[0])
}
