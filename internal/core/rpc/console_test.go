package rpc_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/idgen"
	keysmem "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	rlmem "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var consoleToken = strings.Repeat("c", 32)

type inbox struct {
	mu   sync.Mutex
	list []identity.Mail
}

func (b *inbox) Send(_ context.Context, m identity.Mail) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.list = append(b.list, m)
	return nil
}

// token returns the link token of the newest mail to addr.
func (b *inbox) token(t *testing.T, addr string) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.list) - 1; i >= 0; i-- {
		if strings.EqualFold(b.list[i].To, addr) {
			_, after, ok := strings.Cut(b.list[i].Text, "#token=")
			require.True(t, ok)
			tok, _, _ := strings.Cut(after, "\n")
			return tok
		}
	}
	t.Fatalf("no mail to %s", addr)
	return ""
}

func consoleClient(t *testing.T) (corev1connect.IdentityServiceClient, *inbox) {
	t.Helper()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	m := memory.New()
	keys, err := keysmem.New(nil)
	require.NoError(t, err)
	ids := idgen.New(clk)
	box := &inbox{}
	svc, err := identity.New(identity.Deps{
		Store: memory.NewIdentity(m.Stores().Organizations),
		Tx:    m, Audit: audit.NewRecorder(ids, clk), Keys: keys, Limiter: rlmem.New(clk), Mailer: box, IDs: ids, Clock: clk,
		Logger: slog.New(slog.DiscardHandler),
		// Mail is sent after the answer; run it before the call returns so
		// the inbox holds it (internal/core/identity tests the real runner).
		Spawn: func(step func()) { step() },
	}, identity.Config{Argon2: credential.Params{Memory: 64, Time: 1, Threads: 1}})
	require.NoError(t, err)
	console, err := rpc.NewServiceToken(rpc.ConsoleService, consoleToken)
	require.NoError(t, err)
	worker, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: worker, ConsoleAuthenticator: console,
		Identity: rpc.NewConsoleHandler(svc, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewIdentityServiceClient(srv.Client(), srv.URL), box
}

func TestIdentityServiceAuthentication(t *testing.T) {
	t.Parallel()
	c, _ := consoleClient(t)
	for name, token := range map[string]string{
		"none": "", "worker token": svcToken, "tenant key": "concord_live_abc", "prefix": consoleToken[:31],
	} {
		_, err := c.SignUp(t.Context(), withToken(&corev1.SignUpRequest{Email: "a@example.com", Password: "correct horse battery"}, token))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	require.Error(t, rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: tenantAuth{}, Identity: rpc.NewConsoleHandler(nil, nil)}))

	// Defense in depth: a service principal other than the console.
	ctx := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService})
	_, err := rpc.NewConsoleHandler(nil, nil).SignUp(ctx, connect.NewRequest(&corev1.SignUpRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

func TestIdentityServiceFlow(t *testing.T) {
	t.Parallel()
	client, box := consoleClient(t)
	ctx := t.Context()
	clientInfo := &corev1.ClientInfo{Ip: "192.0.2.1", UserAgent: "test", RequestId: "req-1"}
	const password = "correct horse battery"
	call := func(err error) {
		t.Helper()
		require.NoError(t, err)
	}

	signup := func(email string) string {
		_, err := client.SignUp(ctx, withToken(&corev1.SignUpRequest{Client: clientInfo, Email: email, Password: password}, consoleToken))
		call(err)
		_, err = client.ResendVerification(ctx, withToken(&corev1.ResendVerificationRequest{Client: clientInfo, Email: email}, consoleToken))
		call(err)
		_, err = client.VerifyEmail(ctx, withToken(&corev1.VerifyEmailRequest{Client: clientInfo, Token: box.token(t, email)}, consoleToken))
		call(err)
		res, err := client.Login(ctx, withToken(&corev1.LoginRequest{Client: clientInfo, Email: email, Password: password}, consoleToken))
		call(err)
		return res.Msg.GetSession().GetToken()
	}
	owner := signup("owner@example.com")
	dev := signup("dev@example.com")

	_, err := client.Login(ctx, withToken(&corev1.LoginRequest{Client: clientInfo, Email: "owner@example.com", Password: "wrong password!!"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	got, err := client.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: owner}, consoleToken))
	call(err)
	assert.Equal(t, "owner@example.com", got.Msg.GetUser().GetEmail())
	assert.True(t, got.Msg.GetUser().GetEmailVerified())

	org, err := client.CreateOrganization(ctx, withToken(&corev1.CreateOrganizationRequest{Client: clientInfo, SessionToken: owner, Slug: "acme", Name: "Acme"}, consoleToken))
	call(err)
	orgID := org.Msg.GetMembership().GetOrgId()
	assert.Equal(t, "owner", org.Msg.GetMembership().GetRole())

	inv, err := client.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{Client: clientInfo, SessionToken: owner, OrgId: orgID, Email: "dev@example.com", Role: "developer"}, consoleToken))
	call(err)
	invs, err := client.ListInvitations(ctx, withToken(&corev1.ListInvitationsRequest{SessionToken: owner, OrgId: orgID}, consoleToken))
	call(err)
	require.Len(t, invs.Msg.GetInvitations(), 1)
	acc, err := client.AcceptInvitation(ctx, withToken(&corev1.AcceptInvitationRequest{Client: clientInfo, SessionToken: dev, Token: box.token(t, "dev@example.com")}, consoleToken))
	call(err)
	devID := acc.Msg.GetMembership().GetUserId()
	assert.Equal(t, orgID, acc.Msg.GetMembership().GetOrgId())

	mem, err := client.ListMembers(ctx, withToken(&corev1.ListMembersRequest{SessionToken: dev, OrgId: orgID}, consoleToken))
	call(err)
	assert.Len(t, mem.Msg.GetMembers(), 2)
	_, err = client.UpdateMemberRole(ctx, withToken(&corev1.UpdateMemberRoleRequest{Client: clientInfo, SessionToken: dev, OrgId: orgID, UserId: devID, Role: "admin"}, consoleToken))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a developer cannot promote itself")
	up, err := client.UpdateMemberRole(ctx, withToken(&corev1.UpdateMemberRoleRequest{Client: clientInfo, SessionToken: owner, OrgId: orgID, UserId: devID, Role: "marketer"}, consoleToken))
	call(err)
	assert.Equal(t, "marketer", up.Msg.GetMembership().GetRole())
	ms, err := client.ListMemberships(ctx, withToken(&corev1.ListMembershipsRequest{SessionToken: dev}, consoleToken))
	call(err)
	assert.Len(t, ms.Msg.GetMemberships(), 1)
	_, err = client.RemoveMember(ctx, withToken(&corev1.RemoveMemberRequest{Client: clientInfo, SessionToken: owner, OrgId: orgID, UserId: devID}, consoleToken))
	call(err)
	inv2, err := client.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{Client: clientInfo, SessionToken: owner, OrgId: orgID, Email: "x@example.com", Role: "marketer"}, consoleToken))
	call(err)
	assert.NotEqual(t, inv.Msg.GetInvitation().GetId(), inv2.Msg.GetInvitation().GetId())
	_, err = client.RevokeInvitation(ctx, withToken(&corev1.RevokeInvitationRequest{Client: clientInfo, SessionToken: owner, OrgId: orgID, InvitationId: inv2.Msg.GetInvitation().GetId()}, consoleToken))
	call(err)

	// Sessions.
	ss, err := client.ListSessions(ctx, withToken(&corev1.ListSessionsRequest{SessionToken: owner}, consoleToken))
	call(err)
	require.Len(t, ss.Msg.GetSessions(), 1)
	assert.Equal(t, ss.Msg.GetCurrentSessionId(), ss.Msg.GetSessions()[0].GetId())
	second, err := client.Login(ctx, withToken(&corev1.LoginRequest{Client: clientInfo, Email: "owner@example.com", Password: password}, consoleToken))
	call(err)
	_, err = client.RevokeSession(ctx, withToken(&corev1.RevokeSessionRequest{Client: clientInfo, SessionToken: owner, SessionId: second.Msg.GetSession().GetSession().GetId()}, consoleToken))
	call(err)

	// Password change rotates the session.
	cp, err := client.ChangePassword(ctx, withToken(&corev1.ChangePasswordRequest{Client: clientInfo, SessionToken: owner, CurrentPassword: password, NewPassword: "a brand new password"}, consoleToken))
	call(err)
	owner = cp.Msg.GetSession().GetToken()

	// TOTP.
	en, err := client.EnrollTOTP(ctx, withToken(&corev1.EnrollTOTPRequest{Client: clientInfo, SessionToken: owner, Password: "a brand new password"}, consoleToken))
	call(err)
	assert.True(t, strings.HasPrefix(en.Msg.GetUri(), "otpauth://totp/"))
	_, err = client.ConfirmTOTP(ctx, withToken(&corev1.ConfirmTOTPRequest{Client: clientInfo, SessionToken: owner, Code: "000000"}, consoleToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	// Password reset, then the reset ends every session.
	_, err = client.RequestPasswordReset(ctx, withToken(&corev1.RequestPasswordResetRequest{Client: clientInfo, Email: "owner@example.com"}, consoleToken))
	call(err)
	_, err = client.CompletePasswordReset(ctx, withToken(&corev1.CompletePasswordResetRequest{Client: clientInfo, Token: box.token(t, "owner@example.com"), NewPassword: "third password here"}, consoleToken))
	call(err)
	_, err = client.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: owner}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	_, err = client.Logout(ctx, withToken(&corev1.LogoutRequest{Client: clientInfo, SessionToken: dev}, consoleToken))
	call(err)
	_, err = client.ListSessions(ctx, withToken(&corev1.ListSessionsRequest{SessionToken: dev}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	// Rate limits carry retry_after.
	for range 10 {
		_, _ = client.Login(ctx, withToken(&corev1.LoginRequest{Client: clientInfo, Email: "dev@example.com", Password: "nope nope nope"}, consoleToken))
	}
	_, err = client.Login(ctx, withToken(&corev1.LoginRequest{Client: clientInfo, Email: "dev@example.com", Password: password}, consoleToken))
	r, md, _ := reason.FromError(err)
	assert.Equal(t, reason.RateLimited, r)
	assert.NotEmpty(t, md["retry_after"])
}

// totpUC drives the TOTP and second-step handlers with canned results.
type totpUC struct {
	rpc.ConsoleUseCases
}

func (totpUC) Login(context.Context, identity.Client, string, string) (identity.LoginResult, error) {
	return identity.LoginResult{MFAToken: "cmfa_x"}, nil
}

func (totpUC) LoginMFA(context.Context, identity.Client, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{Token: "cses_x", Session: model.Session{ID: "ses_x", MFAAt: time.Unix(1, 0)}}, nil
}

func (totpUC) ConfirmTOTP(context.Context, identity.Client, string, string) ([]string, identity.NewSession, error) {
	return []string{"abcde-fghjk"}, identity.NewSession{Token: "cses_y"}, nil
}

func (totpUC) DisableTOTP(context.Context, identity.Client, string, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{Token: "cses_z"}, nil
}

func (totpUC) Authenticate(context.Context, string) (identity.Current, error) {
	return identity.Current{}, nil
}

func (totpUC) ListMemberships(context.Context, string) ([]model.Membership, error) {
	return nil, model.ErrUnavailable
}

func TestIdentityServiceSecondStep(t *testing.T) {
	t.Parallel()
	handler := rpc.NewConsoleHandler(totpUC{}, nil)
	ctx := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.ConsoleService})
	lr, err := handler.Login(ctx, connect.NewRequest(&corev1.LoginRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "cmfa_x", lr.Msg.GetMfaToken())
	assert.Nil(t, lr.Msg.GetSession())
	mr, err := handler.LoginMFA(ctx, connect.NewRequest(&corev1.LoginMFARequest{}))
	require.NoError(t, err)
	assert.True(t, mr.Msg.GetSession().GetSession().GetMfa())
	cr, err := handler.ConfirmTOTP(ctx, connect.NewRequest(&corev1.ConfirmTOTPRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []string{"abcde-fghjk"}, cr.Msg.GetRecoveryCodes())
	dr, err := handler.DisableTOTP(ctx, connect.NewRequest(&corev1.DisableTOTPRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "cses_z", dr.Msg.GetSession().GetToken())
	_, err = handler.GetSession(ctx, connect.NewRequest(&corev1.GetSessionRequest{}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// errUC fails every call with ErrNotFound.
type errUC struct{}

var _ rpc.ConsoleUseCases = errUC{}

func (errUC) SignUp(context.Context, identity.Client, string, string) error { return model.ErrNotFound }

func (errUC) ResendVerification(context.Context, identity.Client, string) error {
	return model.ErrNotFound
}

func (errUC) VerifyEmail(context.Context, identity.Client, string) error { return model.ErrNotFound }

func (errUC) Login(context.Context, identity.Client, string, string) (identity.LoginResult, error) {
	return identity.LoginResult{}, model.ErrNotFound
}

func (errUC) LoginMFA(context.Context, identity.Client, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

func (errUC) BeginPasskeyRegistration(context.Context, identity.Client, string, string) (identity.PasskeyCeremony, error) {
	return identity.PasskeyCeremony{}, model.ErrNotFound
}

func (errUC) FinishPasskeyRegistration(context.Context, identity.Client, string, string, string, []byte) (identity.PasskeyAdded, error) {
	return identity.PasskeyAdded{}, model.ErrNotFound
}

func (errUC) BeginPasskeyLogin(context.Context, identity.Client, string) (identity.PasskeyCeremony, error) {
	return identity.PasskeyCeremony{}, model.ErrNotFound
}

func (errUC) FinishPasskeyLogin(context.Context, identity.Client, string, string, []byte) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

func (errUC) ListPasskeys(context.Context, string) ([]model.Passkey, error) {
	return nil, model.ErrNotFound
}

func (errUC) DeletePasskey(context.Context, identity.Client, string, model.PasskeyID, string) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

func (errUC) Authenticate(context.Context, string) (identity.Current, error) {
	return identity.Current{}, model.ErrNotFound
}
func (errUC) Logout(context.Context, identity.Client, string) error { return model.ErrNotFound }
func (errUC) ListSessions(context.Context, string) (identity.Current, []model.Session, error) {
	return identity.Current{}, nil, model.ErrNotFound
}

func (errUC) RevokeSession(context.Context, identity.Client, string, model.SessionID) error {
	return model.ErrNotFound
}

func (errUC) ChangePassword(context.Context, identity.Client, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

func (errUC) RequestPasswordReset(context.Context, identity.Client, string) error {
	return model.ErrNotFound
}

func (errUC) CompletePasswordReset(context.Context, identity.Client, string, string) error {
	return model.ErrNotFound
}

func (errUC) EnrollTOTP(context.Context, identity.Client, string, string) (identity.Enrollment, error) {
	return identity.Enrollment{}, model.ErrNotFound
}

func (errUC) ConfirmTOTP(context.Context, identity.Client, string, string) ([]string, identity.NewSession, error) {
	return nil, identity.NewSession{}, model.ErrNotFound
}

func (errUC) DisableTOTP(context.Context, identity.Client, string, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

func (errUC) CreateOrganization(context.Context, identity.Client, string, string, string) (model.Organization, model.Membership, error) {
	return model.Organization{}, model.Membership{}, model.ErrNotFound
}

func (errUC) ListMemberships(context.Context, string) ([]model.Membership, error) {
	return nil, model.ErrNotFound
}

func (errUC) ListMembers(context.Context, string, model.OrgID, model.PageRequest) (model.Page[model.Membership], error) {
	return model.Page[model.Membership]{}, model.ErrNotFound
}

func (errUC) UpdateMemberRole(context.Context, identity.Client, string, model.OrgID, model.UserID, model.Role) (model.Membership, error) {
	return model.Membership{}, model.ErrNotFound
}

func (errUC) RemoveMember(context.Context, identity.Client, string, model.OrgID, model.UserID) error {
	return model.ErrNotFound
}

func (errUC) CreateInvitation(context.Context, identity.Client, string, model.OrgID, string, model.Role) (model.Invitation, error) {
	return model.Invitation{}, model.ErrNotFound
}

func (errUC) ListInvitations(context.Context, string, model.OrgID) ([]model.Invitation, error) {
	return nil, model.ErrNotFound
}

func (errUC) RevokeInvitation(context.Context, identity.Client, string, model.OrgID, model.InvitationID) error {
	return model.ErrNotFound
}

func (errUC) AcceptInvitation(context.Context, identity.Client, string, string) (model.Membership, error) {
	return model.Membership{}, model.ErrNotFound
}

func (errUC) SSORedirectURL() string { return "" }

func (errUC) SSOConfig(context.Context, string, model.OrgID) (model.SSOConfig, error) {
	return model.SSOConfig{}, model.ErrNotFound
}

func (errUC) PutSSOConfig(context.Context, identity.Client, string, model.OrgID, identity.SSOInput) (model.SSOConfig, error) {
	return model.SSOConfig{}, model.ErrNotFound
}

func (errUC) DeleteSSOConfig(context.Context, identity.Client, string, model.OrgID) error {
	return model.ErrNotFound
}

func (errUC) BeginSSOLogin(context.Context, identity.Client, string) (identity.SSORedirect, error) {
	return identity.SSORedirect{}, model.ErrNotFound
}

func (errUC) CompleteSSOLogin(context.Context, identity.Client, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{}, model.ErrNotFound
}

// ssoUC answers the single sign-on handlers with canned results.
type ssoUC struct{ rpc.ConsoleUseCases }

func (ssoUC) SSORedirectURL() string { return "https://console.example/console/v1/sso/callback" }

func (ssoUC) SSOConfig(_ context.Context, _ string, org model.OrgID) (model.SSOConfig, error) {
	if org == "org_none" {
		return model.SSOConfig{}, nil
	}
	return model.SSOConfig{OrgID: org, Issuer: "https://idp.example", ClientSecretSealed: []byte("sealed"), DefaultRole: model.RoleDeveloper}, nil
}

func (ssoUC) PutSSOConfig(_ context.Context, _ identity.Client, _ string, org model.OrgID, in identity.SSOInput) (model.SSOConfig, error) {
	return model.SSOConfig{OrgID: org, Issuer: in.Issuer, Enabled: in.Enabled}, nil
}

func (ssoUC) DeleteSSOConfig(context.Context, identity.Client, string, model.OrgID) error { return nil }

func (ssoUC) BeginSSOLogin(context.Context, identity.Client, string) (identity.SSORedirect, error) {
	return identity.SSORedirect{AuthorizationURL: "https://idp.example/authorize", State: "csso_x"}, nil
}

func (ssoUC) CompleteSSOLogin(context.Context, identity.Client, string, string, string) (identity.NewSession, error) {
	return identity.NewSession{Token: "cses_sso"}, nil
}

func TestIdentityServiceSingleSignOn(t *testing.T) {
	t.Parallel()
	handler := rpc.NewConsoleHandler(ssoUC{}, nil)
	ctx := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.ConsoleService})

	got, err := handler.GetSSOConfig(ctx, connect.NewRequest(&corev1.GetSSOConfigRequest{OrgId: "org_a"}))
	require.NoError(t, err)
	assert.Equal(t, "https://idp.example", got.Msg.GetConfig().GetIssuer())
	assert.NotContains(t, got.Msg.String(), "sealed", "the client secret never leaves")
	none, err := handler.GetSSOConfig(ctx, connect.NewRequest(&corev1.GetSSOConfigRequest{OrgId: "org_none"}))
	require.NoError(t, err)
	assert.Nil(t, none.Msg.GetConfig())
	assert.NotEmpty(t, none.Msg.GetRedirectUri())

	put, err := handler.PutSSOConfig(ctx, connect.NewRequest(&corev1.PutSSOConfigRequest{OrgId: "org_a", Issuer: "https://idp.example", Enabled: true}))
	require.NoError(t, err)
	assert.True(t, put.Msg.GetConfig().GetEnabled())
	_, err = handler.DeleteSSOConfig(ctx, connect.NewRequest(&corev1.DeleteSSOConfigRequest{OrgId: "org_a"}))
	require.NoError(t, err)
	begun, err := handler.BeginSSOLogin(ctx, connect.NewRequest(&corev1.BeginSSOLoginRequest{Email: "a@example.com"}))
	require.NoError(t, err)
	assert.Equal(t, "csso_x", begun.Msg.GetState())
	done, err := handler.CompleteSSOLogin(ctx, connect.NewRequest(&corev1.CompleteSSOLoginRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "cses_sso", done.Msg.GetSession().GetToken())
}

// TestIdentityServiceErrors runs every handler with a failing use case and
// without the console principal.
func TestIdentityServiceErrors(t *testing.T) {
	t.Parallel()
	handler := rpc.NewConsoleHandler(errUC{}, nil)
	calls := map[string]func(ctx context.Context) error{
		"GetSSOConfig": func(ctx context.Context) error {
			_, e := handler.GetSSOConfig(ctx, connect.NewRequest(&corev1.GetSSOConfigRequest{}))
			return e
		},
		"PutSSOConfig": func(ctx context.Context) error {
			_, e := handler.PutSSOConfig(ctx, connect.NewRequest(&corev1.PutSSOConfigRequest{}))
			return e
		},
		"DeleteSSOConfig": func(ctx context.Context) error {
			_, e := handler.DeleteSSOConfig(ctx, connect.NewRequest(&corev1.DeleteSSOConfigRequest{}))
			return e
		},
		"BeginSSOLogin": func(ctx context.Context) error {
			_, e := handler.BeginSSOLogin(ctx, connect.NewRequest(&corev1.BeginSSOLoginRequest{}))
			return e
		},
		"CompleteSSOLogin": func(ctx context.Context) error {
			_, e := handler.CompleteSSOLogin(ctx, connect.NewRequest(&corev1.CompleteSSOLoginRequest{}))
			return e
		},
		"SignUp": func(ctx context.Context) error {
			_, e := handler.SignUp(ctx, connect.NewRequest(&corev1.SignUpRequest{}))
			return e
		},
		"ResendVerification": func(ctx context.Context) error {
			_, e := handler.ResendVerification(ctx, connect.NewRequest(&corev1.ResendVerificationRequest{}))
			return e
		},
		"VerifyEmail": func(ctx context.Context) error {
			_, e := handler.VerifyEmail(ctx, connect.NewRequest(&corev1.VerifyEmailRequest{}))
			return e
		},
		"Login": func(ctx context.Context) error {
			_, e := handler.Login(ctx, connect.NewRequest(&corev1.LoginRequest{}))
			return e
		},
		"LoginMFA": func(ctx context.Context) error {
			_, e := handler.LoginMFA(ctx, connect.NewRequest(&corev1.LoginMFARequest{}))
			return e
		},
		"GetSession": func(ctx context.Context) error {
			_, e := handler.GetSession(ctx, connect.NewRequest(&corev1.GetSessionRequest{}))
			return e
		},
		"Logout": func(ctx context.Context) error {
			_, e := handler.Logout(ctx, connect.NewRequest(&corev1.LogoutRequest{}))
			return e
		},
		"ListSessions": func(ctx context.Context) error {
			_, e := handler.ListSessions(ctx, connect.NewRequest(&corev1.ListSessionsRequest{}))
			return e
		},
		"RevokeSession": func(ctx context.Context) error {
			_, e := handler.RevokeSession(ctx, connect.NewRequest(&corev1.RevokeSessionRequest{}))
			return e
		},
		"ChangePassword": func(ctx context.Context) error {
			_, e := handler.ChangePassword(ctx, connect.NewRequest(&corev1.ChangePasswordRequest{}))
			return e
		},
		"RequestPasswordReset": func(ctx context.Context) error {
			_, e := handler.RequestPasswordReset(ctx, connect.NewRequest(&corev1.RequestPasswordResetRequest{}))
			return e
		},
		"CompletePasswordReset": func(ctx context.Context) error {
			_, e := handler.CompletePasswordReset(ctx, connect.NewRequest(&corev1.CompletePasswordResetRequest{}))
			return e
		},
		"BeginPasskeyRegistration": func(ctx context.Context) error {
			_, e := handler.BeginPasskeyRegistration(ctx, connect.NewRequest(&corev1.BeginPasskeyRegistrationRequest{}))
			return e
		},
		"FinishPasskeyRegistration": func(ctx context.Context) error {
			_, e := handler.FinishPasskeyRegistration(ctx, connect.NewRequest(&corev1.FinishPasskeyRegistrationRequest{}))
			return e
		},
		"BeginPasskeyLogin": func(ctx context.Context) error {
			_, e := handler.BeginPasskeyLogin(ctx, connect.NewRequest(&corev1.BeginPasskeyLoginRequest{}))
			return e
		},
		"FinishPasskeyLogin": func(ctx context.Context) error {
			_, e := handler.FinishPasskeyLogin(ctx, connect.NewRequest(&corev1.FinishPasskeyLoginRequest{}))
			return e
		},
		"ListPasskeys": func(ctx context.Context) error {
			_, e := handler.ListPasskeys(ctx, connect.NewRequest(&corev1.ListPasskeysRequest{}))
			return e
		},
		"DeletePasskey": func(ctx context.Context) error {
			_, e := handler.DeletePasskey(ctx, connect.NewRequest(&corev1.DeletePasskeyRequest{}))
			return e
		},
		"EnrollTOTP": func(ctx context.Context) error {
			_, e := handler.EnrollTOTP(ctx, connect.NewRequest(&corev1.EnrollTOTPRequest{}))
			return e
		},
		"ConfirmTOTP": func(ctx context.Context) error {
			_, e := handler.ConfirmTOTP(ctx, connect.NewRequest(&corev1.ConfirmTOTPRequest{}))
			return e
		},
		"DisableTOTP": func(ctx context.Context) error {
			_, e := handler.DisableTOTP(ctx, connect.NewRequest(&corev1.DisableTOTPRequest{}))
			return e
		},
		"CreateOrganization": func(ctx context.Context) error {
			_, e := handler.CreateOrganization(ctx, connect.NewRequest(&corev1.CreateOrganizationRequest{}))
			return e
		},
		"ListMemberships": func(ctx context.Context) error {
			_, e := handler.ListMemberships(ctx, connect.NewRequest(&corev1.ListMembershipsRequest{}))
			return e
		},
		"ListMembers": func(ctx context.Context) error {
			_, e := handler.ListMembers(ctx, connect.NewRequest(&corev1.ListMembersRequest{}))
			return e
		},
		"UpdateMemberRole": func(ctx context.Context) error {
			_, e := handler.UpdateMemberRole(ctx, connect.NewRequest(&corev1.UpdateMemberRoleRequest{}))
			return e
		},
		"RemoveMember": func(ctx context.Context) error {
			_, e := handler.RemoveMember(ctx, connect.NewRequest(&corev1.RemoveMemberRequest{}))
			return e
		},
		"CreateInvitation": func(ctx context.Context) error {
			_, e := handler.CreateInvitation(ctx, connect.NewRequest(&corev1.CreateInvitationRequest{}))
			return e
		},
		"ListInvitations": func(ctx context.Context) error {
			_, e := handler.ListInvitations(ctx, connect.NewRequest(&corev1.ListInvitationsRequest{}))
			return e
		},
		"RevokeInvitation": func(ctx context.Context) error {
			_, e := handler.RevokeInvitation(ctx, connect.NewRequest(&corev1.RevokeInvitationRequest{}))
			return e
		},
		"AcceptInvitation": func(ctx context.Context) error {
			_, e := handler.AcceptInvitation(ctx, connect.NewRequest(&corev1.AcceptInvitationRequest{}))
			return e
		},
	}
	console := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.ConsoleService})
	for name, call := range calls {
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(call(console)), name)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(call(t.Context())), "%s without the console principal", name)
	}
}
