package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
)

// ConsoleUseCases is what the IdentityService handler needs (implemented by
// *identity.Service).
type ConsoleUseCases interface {
	SignUp(ctx context.Context, c identity.Client, email, password string) error
	ResendVerification(ctx context.Context, c identity.Client, email string) error
	VerifyEmail(ctx context.Context, c identity.Client, token string) error
	Login(ctx context.Context, c identity.Client, email, password string) (identity.LoginResult, error)
	LoginMFA(ctx context.Context, c identity.Client, mfaToken, code, recoveryCode string) (identity.NewSession, error)
	Authenticate(ctx context.Context, token string) (identity.Current, error)
	Logout(ctx context.Context, c identity.Client, token string) error
	ListSessions(ctx context.Context, token string) (identity.Current, []model.Session, error)
	RevokeSession(ctx context.Context, c identity.Client, token string, id model.SessionID) error
	ChangePassword(ctx context.Context, c identity.Client, token, current, next string) (identity.NewSession, error)
	EraseAccount(ctx context.Context, client identity.Client, token, confirmEmail, password string) error
	RequestPasswordReset(ctx context.Context, c identity.Client, email string) error
	CompletePasswordReset(ctx context.Context, c identity.Client, token, next string) error
	EnrollTOTP(ctx context.Context, c identity.Client, token, password string) (identity.Enrollment, error)
	ConfirmTOTP(ctx context.Context, c identity.Client, token, code string) ([]string, identity.NewSession, error)
	DisableTOTP(ctx context.Context, c identity.Client, token, password, code, recoveryCode string) (identity.NewSession, error)
	BeginPasskeyRegistration(ctx context.Context, c identity.Client, token, password string) (identity.PasskeyCeremony, error)
	FinishPasskeyRegistration(ctx context.Context, c identity.Client, token, challengeToken, name string, credentialJSON []byte) (identity.PasskeyAdded, error)
	BeginPasskeyLogin(ctx context.Context, c identity.Client, mfaToken string) (identity.PasskeyCeremony, error)
	FinishPasskeyLogin(ctx context.Context, c identity.Client, challengeToken, mfaToken string, credentialJSON []byte) (identity.NewSession, error)
	ListPasskeys(ctx context.Context, token string) ([]model.Passkey, error)
	DeletePasskey(ctx context.Context, c identity.Client, token string, id model.PasskeyID, password string) (identity.NewSession, error)
	CreateOrganization(ctx context.Context, c identity.Client, token, slug, name string) (model.Organization, model.Membership, error)
	ListMemberships(ctx context.Context, token string) ([]model.Membership, error)
	ListMembers(ctx context.Context, token string, org model.OrgID, page model.PageRequest) (model.Page[model.Membership], error)
	UpdateMemberRole(ctx context.Context, c identity.Client, token string, org model.OrgID, user model.UserID, role model.Role) (model.Membership, error)
	RemoveMember(ctx context.Context, c identity.Client, token string, org model.OrgID, user model.UserID) error
	CreateInvitation(ctx context.Context, c identity.Client, token string, org model.OrgID, email string, role model.Role) (model.Invitation, error)
	ListInvitations(ctx context.Context, token string, org model.OrgID) ([]model.Invitation, error)
	RevokeInvitation(ctx context.Context, c identity.Client, token string, org model.OrgID, id model.InvitationID) error
	AcceptInvitation(ctx context.Context, c identity.Client, token, invitation string) (model.Membership, error)
}

var _ ConsoleUseCases = (*identity.Service)(nil)

// ConsoleService is the service principal allowed to call IdentityService.
const ConsoleService = "concord-console"

// ConsoleHandler implements corev1connect.IdentityServiceHandler. It is
// mounted behind the service interceptor with the console's own token, so
// neither tenant keys nor the worker token reach it.
type ConsoleHandler struct {
	uc  ConsoleUseCases
	log *slog.Logger
}

var _ corev1connect.IdentityServiceHandler = (*ConsoleHandler)(nil)

// NewConsoleHandler returns the IdentityService handler (log may be nil).
func NewConsoleHandler(uc ConsoleUseCases, log *slog.Logger) *ConsoleHandler {
	return &ConsoleHandler{uc: uc, log: orDiscard(log)}
}

// fail maps a use-case error for the wire.
func (h *ConsoleHandler) fail(ctx context.Context, proc string, err error) error {
	return identFail(ctx, h.log, proc, err)
}

// guard admits only the console service principal; every handler calls it
// first.
func (h *ConsoleHandler) guard(ctx context.Context, proc string) error {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != ConsoleService {
		err = model.ErrPermissionDenied
	}
	if err != nil {
		return h.fail(ctx, proc, err)
	}
	return nil
}

func consoleClient(c *corev1.ClientInfo) identity.Client {
	return identity.Client{IP: c.GetIp(), UserAgent: c.GetUserAgent(), RequestID: c.GetRequestId()}
}

func consoleSession(s *model.Session) *corev1.Session {
	return &corev1.Session{
		Id: string(s.ID), Ip: s.IP, UserAgent: s.UserAgent,
		CreateTime: identTimestamp(s.CreatedAt), LastSeenTime: identTimestamp(s.LastSeenAt),
		IdleExpireTime: identTimestamp(s.IdleExpiresAt), ExpireTime: identTimestamp(s.AbsoluteExpiresAt),
		Mfa: !s.MFAAt.IsZero(),
	}
}

func consoleIssued(ns *identity.NewSession) *corev1.IssuedSession {
	return &corev1.IssuedSession{Token: ns.Token, Session: consoleSession(&ns.Session)}
}

func consoleMembership(m *model.Membership) *corev1.Membership {
	return &corev1.Membership{
		OrgId: string(m.OrgID), UserId: string(m.UserID), Email: m.Email, Role: string(m.Role),
		CreateTime: identTimestamp(m.CreatedAt),
	}
}

func consoleMemberships(ms []model.Membership) []*corev1.Membership {
	out := make([]*corev1.Membership, 0, len(ms))
	for i := range ms {
		out = append(out, consoleMembership(&ms[i]))
	}
	return out
}

func consoleInvitation(inv *model.Invitation) *corev1.Invitation {
	return &corev1.Invitation{
		Id: string(inv.ID), OrgId: string(inv.OrgID), Email: inv.Email, Role: string(inv.Role),
		InvitedBy: string(inv.InvitedBy), CreateTime: identTimestamp(inv.CreatedAt), ExpireTime: identTimestamp(inv.ExpiresAt),
	}
}

// SignUp implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) SignUp(ctx context.Context, req *connect.Request[corev1.SignUpRequest]) (*connect.Response[corev1.SignUpResponse], error) {
	const proc = corev1connect.IdentityServiceSignUpProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.SignUp(ctx, consoleClient(m.GetClient()), m.GetEmail(), m.GetPassword()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.SignUpResponse{}), nil
}

// ResendVerification implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ResendVerification(ctx context.Context, req *connect.Request[corev1.ResendVerificationRequest]) (*connect.Response[corev1.ResendVerificationResponse], error) {
	const proc = corev1connect.IdentityServiceResendVerificationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	if err := h.uc.ResendVerification(ctx, consoleClient(req.Msg.GetClient()), req.Msg.GetEmail()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.ResendVerificationResponse{}), nil
}

// VerifyEmail implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) VerifyEmail(ctx context.Context, req *connect.Request[corev1.VerifyEmailRequest]) (*connect.Response[corev1.VerifyEmailResponse], error) {
	const proc = corev1connect.IdentityServiceVerifyEmailProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	if err := h.uc.VerifyEmail(ctx, consoleClient(req.Msg.GetClient()), req.Msg.GetToken()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.VerifyEmailResponse{}), nil
}

// Login implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) Login(ctx context.Context, req *connect.Request[corev1.LoginRequest]) (*connect.Response[corev1.LoginResponse], error) {
	const proc = corev1connect.IdentityServiceLoginProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	res, err := h.uc.Login(ctx, consoleClient(m.GetClient()), m.GetEmail(), m.GetPassword())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	out := &corev1.LoginResponse{MfaToken: res.MFAToken, TotpAvailable: res.TOTPAvailable, PasskeyAvailable: res.PasskeyAvailable}
	if res.Session != nil {
		out.Session = consoleIssued(res.Session)
	}
	return connect.NewResponse(out), nil
}

// LoginMFA implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) LoginMFA(ctx context.Context, req *connect.Request[corev1.LoginMFARequest]) (*connect.Response[corev1.LoginMFAResponse], error) {
	const proc = corev1connect.IdentityServiceLoginMFAProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ns, err := h.uc.LoginMFA(ctx, consoleClient(m.GetClient()), m.GetMfaToken(), m.GetCode(), m.GetRecoveryCode())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.LoginMFAResponse{Session: consoleIssued(&ns)}), nil
}

// GetSession implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) GetSession(ctx context.Context, req *connect.Request[corev1.GetSessionRequest]) (*connect.Response[corev1.GetSessionResponse], error) {
	const proc = corev1connect.IdentityServiceGetSessionProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	cur, err := h.uc.Authenticate(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	memberships, err := h.uc.ListMemberships(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	u := cur.User
	return connect.NewResponse(&corev1.GetSessionResponse{
		User: &corev1.User{
			Id: string(u.ID), Email: u.Email, EmailVerified: u.EmailVerified(), TotpEnabled: u.TOTPEnabled(),
			PasskeyEnabled: u.PasskeyEnabled, CreateTime: identTimestamp(u.CreatedAt),
		},
		Session:     consoleSession(&cur.Session),
		Memberships: consoleMemberships(memberships),
	}), nil
}

// Logout implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) Logout(ctx context.Context, req *connect.Request[corev1.LogoutRequest]) (*connect.Response[corev1.LogoutResponse], error) {
	const proc = corev1connect.IdentityServiceLogoutProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	if err := h.uc.Logout(ctx, consoleClient(req.Msg.GetClient()), req.Msg.GetSessionToken()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.LogoutResponse{}), nil
}

// ListSessions implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ListSessions(ctx context.Context, req *connect.Request[corev1.ListSessionsRequest]) (*connect.Response[corev1.ListSessionsResponse], error) {
	const proc = corev1connect.IdentityServiceListSessionsProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	cur, list, err := h.uc.ListSessions(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	out := make([]*corev1.Session, 0, len(list))
	for i := range list {
		out = append(out, consoleSession(&list[i]))
	}
	return connect.NewResponse(&corev1.ListSessionsResponse{Sessions: out, CurrentSessionId: string(cur.Session.ID)}), nil
}

// RevokeSession implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) RevokeSession(ctx context.Context, req *connect.Request[corev1.RevokeSessionRequest]) (*connect.Response[corev1.RevokeSessionResponse], error) {
	const proc = corev1connect.IdentityServiceRevokeSessionProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.RevokeSession(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.SessionID(m.GetSessionId())); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeSessionResponse{}), nil
}

// ChangePassword implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ChangePassword(ctx context.Context, req *connect.Request[corev1.ChangePasswordRequest]) (*connect.Response[corev1.ChangePasswordResponse], error) {
	const proc = corev1connect.IdentityServiceChangePasswordProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ns, err := h.uc.ChangePassword(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetCurrentPassword(), m.GetNewPassword())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.ChangePasswordResponse{Session: consoleIssued(&ns)}), nil
}

// EraseAccount implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) EraseAccount(ctx context.Context, req *connect.Request[corev1.EraseAccountRequest]) (*connect.Response[corev1.EraseAccountResponse], error) {
	const proc = corev1connect.IdentityServiceEraseAccountProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.EraseAccount(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetConfirmEmail(), m.GetCurrentPassword()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.EraseAccountResponse{}), nil
}

// RequestPasswordReset implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) RequestPasswordReset(ctx context.Context, req *connect.Request[corev1.RequestPasswordResetRequest]) (*connect.Response[corev1.RequestPasswordResetResponse], error) {
	const proc = corev1connect.IdentityServiceRequestPasswordResetProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	if err := h.uc.RequestPasswordReset(ctx, consoleClient(req.Msg.GetClient()), req.Msg.GetEmail()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.RequestPasswordResetResponse{}), nil
}

// CompletePasswordReset implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) CompletePasswordReset(ctx context.Context, req *connect.Request[corev1.CompletePasswordResetRequest]) (*connect.Response[corev1.CompletePasswordResetResponse], error) {
	const proc = corev1connect.IdentityServiceCompletePasswordResetProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.CompletePasswordReset(ctx, consoleClient(m.GetClient()), m.GetToken(), m.GetNewPassword()); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.CompletePasswordResetResponse{}), nil
}

// EnrollTOTP implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) EnrollTOTP(ctx context.Context, req *connect.Request[corev1.EnrollTOTPRequest]) (*connect.Response[corev1.EnrollTOTPResponse], error) {
	const proc = corev1connect.IdentityServiceEnrollTOTPProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	en, err := h.uc.EnrollTOTP(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetPassword())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.EnrollTOTPResponse{Secret: en.Secret, Uri: en.URI}), nil
}

// ConfirmTOTP implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ConfirmTOTP(ctx context.Context, req *connect.Request[corev1.ConfirmTOTPRequest]) (*connect.Response[corev1.ConfirmTOTPResponse], error) {
	const proc = corev1connect.IdentityServiceConfirmTOTPProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	codes, ns, err := h.uc.ConfirmTOTP(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetCode())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.ConfirmTOTPResponse{RecoveryCodes: codes, Session: consoleIssued(&ns)}), nil
}

// DisableTOTP implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) DisableTOTP(ctx context.Context, req *connect.Request[corev1.DisableTOTPRequest]) (*connect.Response[corev1.DisableTOTPResponse], error) {
	const proc = corev1connect.IdentityServiceDisableTOTPProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	ns, err := h.uc.DisableTOTP(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetPassword(), m.GetCode(), m.GetRecoveryCode())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.DisableTOTPResponse{Session: consoleIssued(&ns)}), nil
}

// CreateOrganization implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) CreateOrganization(ctx context.Context, req *connect.Request[corev1.CreateOrganizationRequest]) (*connect.Response[corev1.CreateOrganizationResponse], error) {
	const proc = corev1connect.IdentityServiceCreateOrganizationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	org, mem, err := h.uc.CreateOrganization(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetSlug(), m.GetName())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.CreateOrganizationResponse{Membership: consoleMembership(&mem), Slug: org.Slug, Name: org.Name}), nil
}

// ListMemberships implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ListMemberships(ctx context.Context, req *connect.Request[corev1.ListMembershipsRequest]) (*connect.Response[corev1.ListMembershipsResponse], error) {
	const proc = corev1connect.IdentityServiceListMembershipsProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	ms, err := h.uc.ListMemberships(ctx, req.Msg.GetSessionToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.ListMembershipsResponse{Memberships: consoleMemberships(ms)}), nil
}

// ListMembers implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ListMembers(ctx context.Context, req *connect.Request[corev1.ListMembersRequest]) (*connect.Response[corev1.ListMembersResponse], error) {
	const proc = corev1connect.IdentityServiceListMembersProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	page, err := h.uc.ListMembers(ctx, m.GetSessionToken(), model.OrgID(m.GetOrgId()), identPageRequest(m.GetPage()))
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.ListMembersResponse{Members: consoleMemberships(page.Items), Page: identPageResponse(page.NextCursor)}), nil
}

// UpdateMemberRole implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) UpdateMemberRole(ctx context.Context, req *connect.Request[corev1.UpdateMemberRoleRequest]) (*connect.Response[corev1.UpdateMemberRoleResponse], error) {
	const proc = corev1connect.IdentityServiceUpdateMemberRoleProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	mem, err := h.uc.UpdateMemberRole(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId()),
		model.UserID(m.GetUserId()), model.Role(m.GetRole()))
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateMemberRoleResponse{Membership: consoleMembership(&mem)}), nil
}

// RemoveMember implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) RemoveMember(ctx context.Context, req *connect.Request[corev1.RemoveMemberRequest]) (*connect.Response[corev1.RemoveMemberResponse], error) {
	const proc = corev1connect.IdentityServiceRemoveMemberProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.RemoveMember(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId()), model.UserID(m.GetUserId())); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.RemoveMemberResponse{}), nil
}

// CreateInvitation implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) CreateInvitation(ctx context.Context, req *connect.Request[corev1.CreateInvitationRequest]) (*connect.Response[corev1.CreateInvitationResponse], error) {
	const proc = corev1connect.IdentityServiceCreateInvitationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	inv, err := h.uc.CreateInvitation(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId()), m.GetEmail(), model.Role(m.GetRole()))
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.CreateInvitationResponse{Invitation: consoleInvitation(&inv)}), nil
}

// ListInvitations implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) ListInvitations(ctx context.Context, req *connect.Request[corev1.ListInvitationsRequest]) (*connect.Response[corev1.ListInvitationsResponse], error) {
	const proc = corev1connect.IdentityServiceListInvitationsProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	list, err := h.uc.ListInvitations(ctx, req.Msg.GetSessionToken(), model.OrgID(req.Msg.GetOrgId()))
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	out := make([]*corev1.Invitation, 0, len(list))
	for i := range list {
		out = append(out, consoleInvitation(&list[i]))
	}
	return connect.NewResponse(&corev1.ListInvitationsResponse{Invitations: out}), nil
}

// RevokeInvitation implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) RevokeInvitation(ctx context.Context, req *connect.Request[corev1.RevokeInvitationRequest]) (*connect.Response[corev1.RevokeInvitationResponse], error) {
	const proc = corev1connect.IdentityServiceRevokeInvitationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	if err := h.uc.RevokeInvitation(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), model.OrgID(m.GetOrgId()), model.InvitationID(m.GetInvitationId())); err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.RevokeInvitationResponse{}), nil
}

// AcceptInvitation implements corev1connect.IdentityServiceHandler.
func (h *ConsoleHandler) AcceptInvitation(ctx context.Context, req *connect.Request[corev1.AcceptInvitationRequest]) (*connect.Response[corev1.AcceptInvitationResponse], error) {
	const proc = corev1connect.IdentityServiceAcceptInvitationProcedure
	if err := h.guard(ctx, proc); err != nil {
		return nil, err
	}
	m := req.Msg
	mem, err := h.uc.AcceptInvitation(ctx, consoleClient(m.GetClient()), m.GetSessionToken(), m.GetToken())
	if err != nil {
		return nil, h.fail(ctx, proc, err)
	}
	return connect.NewResponse(&corev1.AcceptInvitationResponse{Membership: consoleMembership(&mem)}), nil
}
