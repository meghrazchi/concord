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
	c, box := consoleClient(t)
	ctx := t.Context()
	cl := &corev1.ClientInfo{Ip: "192.0.2.1", UserAgent: "test", RequestId: "req-1"}
	const pw = "correct horse battery"
	call := func(err error) {
		t.Helper()
		require.NoError(t, err)
	}

	signup := func(email string) string {
		_, err := c.SignUp(ctx, withToken(&corev1.SignUpRequest{Client: cl, Email: email, Password: pw}, consoleToken))
		call(err)
		_, err = c.ResendVerification(ctx, withToken(&corev1.ResendVerificationRequest{Client: cl, Email: email}, consoleToken))
		call(err)
		_, err = c.VerifyEmail(ctx, withToken(&corev1.VerifyEmailRequest{Client: cl, Token: box.token(t, email)}, consoleToken))
		call(err)
		res, err := c.Login(ctx, withToken(&corev1.LoginRequest{Client: cl, Email: email, Password: pw}, consoleToken))
		call(err)
		return res.Msg.GetSession().GetToken()
	}
	owner := signup("owner@example.com")
	dev := signup("dev@example.com")

	_, err := c.Login(ctx, withToken(&corev1.LoginRequest{Client: cl, Email: "owner@example.com", Password: "wrong password!!"}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	got, err := c.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: owner}, consoleToken))
	call(err)
	assert.Equal(t, "owner@example.com", got.Msg.GetUser().GetEmail())
	assert.True(t, got.Msg.GetUser().GetEmailVerified())

	org, err := c.CreateOrganization(ctx, withToken(&corev1.CreateOrganizationRequest{Client: cl, SessionToken: owner, Slug: "acme", Name: "Acme"}, consoleToken))
	call(err)
	orgID := org.Msg.GetMembership().GetOrgId()
	assert.Equal(t, "owner", org.Msg.GetMembership().GetRole())

	inv, err := c.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{Client: cl, SessionToken: owner, OrgId: orgID, Email: "dev@example.com", Role: "developer"}, consoleToken))
	call(err)
	invs, err := c.ListInvitations(ctx, withToken(&corev1.ListInvitationsRequest{SessionToken: owner, OrgId: orgID}, consoleToken))
	call(err)
	require.Len(t, invs.Msg.GetInvitations(), 1)
	acc, err := c.AcceptInvitation(ctx, withToken(&corev1.AcceptInvitationRequest{Client: cl, SessionToken: dev, Token: box.token(t, "dev@example.com")}, consoleToken))
	call(err)
	devID := acc.Msg.GetMembership().GetUserId()
	assert.Equal(t, orgID, acc.Msg.GetMembership().GetOrgId())

	mem, err := c.ListMembers(ctx, withToken(&corev1.ListMembersRequest{SessionToken: dev, OrgId: orgID}, consoleToken))
	call(err)
	assert.Len(t, mem.Msg.GetMembers(), 2)
	_, err = c.UpdateMemberRole(ctx, withToken(&corev1.UpdateMemberRoleRequest{Client: cl, SessionToken: dev, OrgId: orgID, UserId: devID, Role: "admin"}, consoleToken))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a developer cannot promote itself")
	up, err := c.UpdateMemberRole(ctx, withToken(&corev1.UpdateMemberRoleRequest{Client: cl, SessionToken: owner, OrgId: orgID, UserId: devID, Role: "marketer"}, consoleToken))
	call(err)
	assert.Equal(t, "marketer", up.Msg.GetMembership().GetRole())
	ms, err := c.ListMemberships(ctx, withToken(&corev1.ListMembershipsRequest{SessionToken: dev}, consoleToken))
	call(err)
	assert.Len(t, ms.Msg.GetMemberships(), 1)
	_, err = c.RemoveMember(ctx, withToken(&corev1.RemoveMemberRequest{Client: cl, SessionToken: owner, OrgId: orgID, UserId: devID}, consoleToken))
	call(err)
	inv2, err := c.CreateInvitation(ctx, withToken(&corev1.CreateInvitationRequest{Client: cl, SessionToken: owner, OrgId: orgID, Email: "x@example.com", Role: "marketer"}, consoleToken))
	call(err)
	assert.NotEqual(t, inv.Msg.GetInvitation().GetId(), inv2.Msg.GetInvitation().GetId())
	_, err = c.RevokeInvitation(ctx, withToken(&corev1.RevokeInvitationRequest{Client: cl, SessionToken: owner, OrgId: orgID, InvitationId: inv2.Msg.GetInvitation().GetId()}, consoleToken))
	call(err)

	// Sessions.
	ss, err := c.ListSessions(ctx, withToken(&corev1.ListSessionsRequest{SessionToken: owner}, consoleToken))
	call(err)
	require.Len(t, ss.Msg.GetSessions(), 1)
	assert.Equal(t, ss.Msg.GetCurrentSessionId(), ss.Msg.GetSessions()[0].GetId())
	second, err := c.Login(ctx, withToken(&corev1.LoginRequest{Client: cl, Email: "owner@example.com", Password: pw}, consoleToken))
	call(err)
	_, err = c.RevokeSession(ctx, withToken(&corev1.RevokeSessionRequest{Client: cl, SessionToken: owner, SessionId: second.Msg.GetSession().GetSession().GetId()}, consoleToken))
	call(err)

	// Password change rotates the session.
	cp, err := c.ChangePassword(ctx, withToken(&corev1.ChangePasswordRequest{Client: cl, SessionToken: owner, CurrentPassword: pw, NewPassword: "a brand new password"}, consoleToken))
	call(err)
	owner = cp.Msg.GetSession().GetToken()

	// TOTP.
	en, err := c.EnrollTOTP(ctx, withToken(&corev1.EnrollTOTPRequest{Client: cl, SessionToken: owner, Password: "a brand new password"}, consoleToken))
	call(err)
	assert.True(t, strings.HasPrefix(en.Msg.GetUri(), "otpauth://totp/"))
	_, err = c.ConfirmTOTP(ctx, withToken(&corev1.ConfirmTOTPRequest{Client: cl, SessionToken: owner, Code: "000000"}, consoleToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	// Password reset, then the reset ends every session.
	_, err = c.RequestPasswordReset(ctx, withToken(&corev1.RequestPasswordResetRequest{Client: cl, Email: "owner@example.com"}, consoleToken))
	call(err)
	_, err = c.CompletePasswordReset(ctx, withToken(&corev1.CompletePasswordResetRequest{Client: cl, Token: box.token(t, "owner@example.com"), NewPassword: "third password here"}, consoleToken))
	call(err)
	_, err = c.GetSession(ctx, withToken(&corev1.GetSessionRequest{SessionToken: owner}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	_, err = c.Logout(ctx, withToken(&corev1.LogoutRequest{Client: cl, SessionToken: dev}, consoleToken))
	call(err)
	_, err = c.ListSessions(ctx, withToken(&corev1.ListSessionsRequest{SessionToken: dev}, consoleToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	// Rate limits carry retry_after.
	for range 10 {
		_, _ = c.Login(ctx, withToken(&corev1.LoginRequest{Client: cl, Email: "dev@example.com", Password: "nope nope nope"}, consoleToken))
	}
	_, err = c.Login(ctx, withToken(&corev1.LoginRequest{Client: cl, Email: "dev@example.com", Password: pw}, consoleToken))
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
	h := rpc.NewConsoleHandler(totpUC{}, nil)
	ctx := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.ConsoleService})
	lr, err := h.Login(ctx, connect.NewRequest(&corev1.LoginRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "cmfa_x", lr.Msg.GetMfaToken())
	assert.Nil(t, lr.Msg.GetSession())
	mr, err := h.LoginMFA(ctx, connect.NewRequest(&corev1.LoginMFARequest{}))
	require.NoError(t, err)
	assert.True(t, mr.Msg.GetSession().GetSession().GetMfa())
	cr, err := h.ConfirmTOTP(ctx, connect.NewRequest(&corev1.ConfirmTOTPRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []string{"abcde-fghjk"}, cr.Msg.GetRecoveryCodes())
	dr, err := h.DisableTOTP(ctx, connect.NewRequest(&corev1.DisableTOTPRequest{}))
	require.NoError(t, err)
	assert.Equal(t, "cses_z", dr.Msg.GetSession().GetToken())
	_, err = h.GetSession(ctx, connect.NewRequest(&corev1.GetSessionRequest{}))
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

// TestIdentityServiceErrors runs every handler with a failing use case and
// without the console principal.
func TestIdentityServiceErrors(t *testing.T) {
	t.Parallel()
	h := rpc.NewConsoleHandler(errUC{}, nil)
	calls := map[string]func(ctx context.Context) error{
		"SignUp": func(ctx context.Context) error {
			_, e := h.SignUp(ctx, connect.NewRequest(&corev1.SignUpRequest{}))
			return e
		},
		"ResendVerification": func(ctx context.Context) error {
			_, e := h.ResendVerification(ctx, connect.NewRequest(&corev1.ResendVerificationRequest{}))
			return e
		},
		"VerifyEmail": func(ctx context.Context) error {
			_, e := h.VerifyEmail(ctx, connect.NewRequest(&corev1.VerifyEmailRequest{}))
			return e
		},
		"Login": func(ctx context.Context) error {
			_, e := h.Login(ctx, connect.NewRequest(&corev1.LoginRequest{}))
			return e
		},
		"LoginMFA": func(ctx context.Context) error {
			_, e := h.LoginMFA(ctx, connect.NewRequest(&corev1.LoginMFARequest{}))
			return e
		},
		"GetSession": func(ctx context.Context) error {
			_, e := h.GetSession(ctx, connect.NewRequest(&corev1.GetSessionRequest{}))
			return e
		},
		"Logout": func(ctx context.Context) error {
			_, e := h.Logout(ctx, connect.NewRequest(&corev1.LogoutRequest{}))
			return e
		},
		"ListSessions": func(ctx context.Context) error {
			_, e := h.ListSessions(ctx, connect.NewRequest(&corev1.ListSessionsRequest{}))
			return e
		},
		"RevokeSession": func(ctx context.Context) error {
			_, e := h.RevokeSession(ctx, connect.NewRequest(&corev1.RevokeSessionRequest{}))
			return e
		},
		"ChangePassword": func(ctx context.Context) error {
			_, e := h.ChangePassword(ctx, connect.NewRequest(&corev1.ChangePasswordRequest{}))
			return e
		},
		"RequestPasswordReset": func(ctx context.Context) error {
			_, e := h.RequestPasswordReset(ctx, connect.NewRequest(&corev1.RequestPasswordResetRequest{}))
			return e
		},
		"CompletePasswordReset": func(ctx context.Context) error {
			_, e := h.CompletePasswordReset(ctx, connect.NewRequest(&corev1.CompletePasswordResetRequest{}))
			return e
		},
		"EnrollTOTP": func(ctx context.Context) error {
			_, e := h.EnrollTOTP(ctx, connect.NewRequest(&corev1.EnrollTOTPRequest{}))
			return e
		},
		"ConfirmTOTP": func(ctx context.Context) error {
			_, e := h.ConfirmTOTP(ctx, connect.NewRequest(&corev1.ConfirmTOTPRequest{}))
			return e
		},
		"DisableTOTP": func(ctx context.Context) error {
			_, e := h.DisableTOTP(ctx, connect.NewRequest(&corev1.DisableTOTPRequest{}))
			return e
		},
		"CreateOrganization": func(ctx context.Context) error {
			_, e := h.CreateOrganization(ctx, connect.NewRequest(&corev1.CreateOrganizationRequest{}))
			return e
		},
		"ListMemberships": func(ctx context.Context) error {
			_, e := h.ListMemberships(ctx, connect.NewRequest(&corev1.ListMembershipsRequest{}))
			return e
		},
		"ListMembers": func(ctx context.Context) error {
			_, e := h.ListMembers(ctx, connect.NewRequest(&corev1.ListMembersRequest{}))
			return e
		},
		"UpdateMemberRole": func(ctx context.Context) error {
			_, e := h.UpdateMemberRole(ctx, connect.NewRequest(&corev1.UpdateMemberRoleRequest{}))
			return e
		},
		"RemoveMember": func(ctx context.Context) error {
			_, e := h.RemoveMember(ctx, connect.NewRequest(&corev1.RemoveMemberRequest{}))
			return e
		},
		"CreateInvitation": func(ctx context.Context) error {
			_, e := h.CreateInvitation(ctx, connect.NewRequest(&corev1.CreateInvitationRequest{}))
			return e
		},
		"ListInvitations": func(ctx context.Context) error {
			_, e := h.ListInvitations(ctx, connect.NewRequest(&corev1.ListInvitationsRequest{}))
			return e
		},
		"RevokeInvitation": func(ctx context.Context) error {
			_, e := h.RevokeInvitation(ctx, connect.NewRequest(&corev1.RevokeInvitationRequest{}))
			return e
		},
		"AcceptInvitation": func(ctx context.Context) error {
			_, e := h.AcceptInvitation(ctx, connect.NewRequest(&corev1.AcceptInvitationRequest{}))
			return e
		},
	}
	console := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.ConsoleService})
	for name, call := range calls {
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(call(console)), name)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(call(t.Context())), "%s without the console principal", name)
	}
}
