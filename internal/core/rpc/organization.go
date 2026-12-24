package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
)

// OrganizationUseCases is what the OrganizationService and AdminService
// handlers need (implemented by *organization.Service).
type OrganizationUseCases interface {
	Get(ctx context.Context, org model.OrgID) (model.Organization, error)
	Update(ctx context.Context, org model.OrgID, actor model.UserID, update model.OrganizationUpdate, requestID string) (model.Organization, error)
	RequestDeletion(ctx context.Context, org model.OrgID, actor model.UserID, confirmSlug, requestID string) (model.Organization, error)
	Suspend(ctx context.Context, org model.OrgID, service string, code model.SuspensionCode, requestID string) (model.Organization, error)
	Resume(ctx context.Context, org model.OrgID, service, requestID string) (model.Organization, error)
	Restore(ctx context.Context, org model.OrgID, service, requestID string) (model.Organization, error)
	SetPlan(ctx context.Context, org model.OrgID, service, plan, requestID string) (model.Organization, error)
}

var _ OrganizationUseCases = (*organization.Service)(nil)

// MemberAuthorizer resolves a console session to its membership of an
// organization and checks a scope (implemented by *identity.Service).
type MemberAuthorizer interface {
	Authorize(ctx context.Context, token string, org model.OrgID, scope model.Scope) (identity.Member, error)
}

var _ MemberAuthorizer = (*identity.Service)(nil)

// OrganizationHandler implements corev1connect.OrganizationServiceHandler.
// Like IdentityService it is mounted behind the console token only. The
// session names the caller; a non-member sees NOT_FOUND, a member without
// the scope PERMISSION_DENIED.
type OrganizationHandler struct {
	uc     OrganizationUseCases
	member MemberAuthorizer
	log    *slog.Logger
}

var _ corev1connect.OrganizationServiceHandler = (*OrganizationHandler)(nil)

// NewOrganizationHandler returns the OrganizationService handler (log may be
// nil).
func NewOrganizationHandler(uc OrganizationUseCases, member MemberAuthorizer, log *slog.Logger) *OrganizationHandler {
	return &OrganizationHandler{uc: uc, member: member, log: orDiscard(log)}
}

// authorize admits the console service and resolves the caller for scope.
func (h *OrganizationHandler) authorize(ctx context.Context, proc, sessionToken, rawOrg string, scope model.Scope) (model.OrgID, identity.Member, error) {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != ConsoleService {
		err = model.ErrPermissionDenied
	}
	var org model.OrgID
	if err == nil {
		org, err = model.ParseOrgID(rawOrg)
	}
	var member identity.Member
	if err == nil {
		member, err = h.member.Authorize(ctx, sessionToken, org, scope)
	}
	if err != nil {
		return "", identity.Member{}, identFail(ctx, h.log, proc, err)
	}
	return org, member, nil
}

func organizationMessage(org *model.Organization) *corev1.Organization {
	return &corev1.Organization{
		Id: string(org.ID), Slug: org.Slug, Name: org.Name,
		TxBodyPurgeDays: int32(org.TxBodyPurgeDays), //nolint:gosec // G115: validated to 0 to 90.
		Suspended:       org.Suspended(),
		Plan:            org.Plan,
		PurgeTime:       identTimestamp(org.PurgeAfter()),
	}
}

// GetOrganization returns the organization to a member.
func (h *OrganizationHandler) GetOrganization(ctx context.Context, req *connect.Request[corev1.GetOrganizationRequest]) (*connect.Response[corev1.GetOrganizationResponse], error) {
	const proc = corev1connect.OrganizationServiceGetOrganizationProcedure
	org, _, err := h.authorize(ctx, proc, req.Msg.GetSessionToken(), req.Msg.GetOrgId(), model.ScopeMemberRead)
	if err != nil {
		return nil, err
	}
	got, err := h.uc.Get(ctx, org)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// UpdateOrganization changes the organization's name and settings.
func (h *OrganizationHandler) UpdateOrganization(ctx context.Context, req *connect.Request[corev1.UpdateOrganizationRequest]) (*connect.Response[corev1.UpdateOrganizationResponse], error) {
	const proc = corev1connect.OrganizationServiceUpdateOrganizationProcedure
	msg := req.Msg
	org, member, err := h.authorize(ctx, proc, msg.GetSessionToken(), msg.GetOrgId(), model.ScopeOrgWrite)
	if err != nil {
		return nil, err
	}
	update := model.OrganizationUpdate{Name: msg.Name}
	if msg.TxBodyPurgeDays != nil {
		days := int(msg.GetTxBodyPurgeDays())
		update.TxBodyPurgeDays = &days
	}
	got, err := h.uc.Update(ctx, org, member.Current.User.ID, update, msg.GetClient().GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// DeleteOrganization requests the deletion of the organization; only its
// owner may.
func (h *OrganizationHandler) DeleteOrganization(ctx context.Context, req *connect.Request[corev1.DeleteOrganizationRequest]) (*connect.Response[corev1.DeleteOrganizationResponse], error) {
	const proc = corev1connect.OrganizationServiceDeleteOrganizationProcedure
	msg := req.Msg
	org, member, err := h.authorize(ctx, proc, msg.GetSessionToken(), msg.GetOrgId(), model.ScopeOrgWrite)
	if err != nil {
		return nil, err
	}
	if member.Membership.Role != model.RoleOwner {
		return nil, identFail(ctx, h.log, proc, model.ErrPermissionDenied)
	}
	got, err := h.uc.RequestDeletion(ctx, org, member.Current.User.ID, msg.GetConfirmSlug(), msg.GetClient().GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// AdminService is the service principal allowed to call AdminService (the
// platform staff tooling, authenticated with CONCORD_ADMIN_TOKEN).
const AdminService = "concord-admin"

// AdminHandler implements corev1connect.AdminServiceHandler. It is mounted
// behind the service interceptor over the admin authenticator only.
type AdminHandler struct {
	uc       OrganizationUseCases
	tracking TrackingCertificateUseCases
	settings StaffSettingsUseCases
	disputes StaffDisputeUseCases
	credits  StaffCreditUseCases
	billing  StaffBillingUseCases
	audit    StaffAuditUseCases
	log      *slog.Logger
}

// TrackingCertificateUseCases is what AdminService needs to record that the
// certificate of a domain's tracking host is installed (implemented by
// *domain.Service).
type TrackingCertificateUseCases interface {
	// SetTrackingCertificate records the state for the domain named name,
	// audited with service as the actor.
	SetTrackingCertificate(ctx context.Context, name string, ready bool, service, requestID string) (model.Domain, error)
}

var _ corev1connect.AdminServiceHandler = (*AdminHandler)(nil)

// NewAdminHandler returns the AdminService handler (log may be nil).
func NewAdminHandler(uc OrganizationUseCases, log *slog.Logger) *AdminHandler {
	return &AdminHandler{uc: uc, log: orDiscard(log)}
}

// WithTrackingCertificates turns on SetDomainTrackingCertificate; without it
// the call answers NOT_FOUND. It returns h.
func (h *AdminHandler) WithTrackingCertificates(uc TrackingCertificateUseCases) *AdminHandler {
	h.tracking = uc
	return h
}

// WithSettings turns on the settings RPCs (GetOrganizationSettings,
// SetSettingOverride, ClearSettingOverride and SetPlatformSetting); without
// it they answer NOT_FOUND. It returns h.
func (h *AdminHandler) WithSettings(uc StaffSettingsUseCases) *AdminHandler {
	h.settings = uc
	return h
}

// SetDomainTrackingCertificate records whether the certificate of a domain's
// tracking host is installed.
func (h *AdminHandler) SetDomainTrackingCertificate(ctx context.Context, req *connect.Request[corev1.SetDomainTrackingCertificateRequest]) (*connect.Response[corev1.SetDomainTrackingCertificateResponse], error) {
	const proc = corev1connect.AdminServiceSetDomainTrackingCertificateProcedure
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.tracking == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	got, err := h.tracking.SetTrackingCertificate(ctx, req.Msg.GetDomain(), req.Msg.GetReady(), svc.Name, req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.SetDomainTrackingCertificateResponse{Domain: identDomain(&got)}), nil
}

// admit admits the admin service only and parses the organization ID.
func (h *AdminHandler) admit(ctx context.Context, proc, rawOrg string) (model.OrgID, string, error) {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	var org model.OrgID
	if err == nil {
		org, err = model.ParseOrgID(rawOrg)
	}
	if err != nil {
		return "", "", identFail(ctx, h.log, proc, err)
	}
	return org, svc.Name, nil
}

func suspensionCode(code corev1.SuspensionCode) model.SuspensionCode {
	switch code {
	case corev1.SuspensionCode_SUSPENSION_CODE_ABUSE:
		return model.SuspendAbuse
	case corev1.SuspensionCode_SUSPENSION_CODE_PAYMENT:
		return model.SuspendPayment
	case corev1.SuspensionCode_SUSPENSION_CODE_LEGAL:
		return model.SuspendLegal
	case corev1.SuspensionCode_SUSPENSION_CODE_SECURITY:
		return model.SuspendSecurity
	case corev1.SuspensionCode_SUSPENSION_CODE_CUSTOMER_REQUEST:
		return model.SuspendRequested
	case corev1.SuspensionCode_SUSPENSION_CODE_UNSPECIFIED:
		return ""
	}
	return ""
}

// SuspendOrganization suspends an organization.
func (h *AdminHandler) SuspendOrganization(ctx context.Context, req *connect.Request[corev1.SuspendOrganizationRequest]) (*connect.Response[corev1.SuspendOrganizationResponse], error) {
	const proc = corev1connect.AdminServiceSuspendOrganizationProcedure
	org, service, err := h.admit(ctx, proc, req.Msg.GetOrgId())
	if err != nil {
		return nil, err
	}
	got, err := h.uc.Suspend(ctx, org, service, suspensionCode(req.Msg.GetCode()), req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.SuspendOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// ResumeOrganization lifts a suspension.
func (h *AdminHandler) ResumeOrganization(ctx context.Context, req *connect.Request[corev1.ResumeOrganizationRequest]) (*connect.Response[corev1.ResumeOrganizationResponse], error) {
	const proc = corev1connect.AdminServiceResumeOrganizationProcedure
	org, service, err := h.admit(ctx, proc, req.Msg.GetOrgId())
	if err != nil {
		return nil, err
	}
	got, err := h.uc.Resume(ctx, org, service, req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ResumeOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// RestoreOrganization cancels a pending deletion.
func (h *AdminHandler) RestoreOrganization(ctx context.Context, req *connect.Request[corev1.RestoreOrganizationRequest]) (*connect.Response[corev1.RestoreOrganizationResponse], error) {
	const proc = corev1connect.AdminServiceRestoreOrganizationProcedure
	org, service, err := h.admit(ctx, proc, req.Msg.GetOrgId())
	if err != nil {
		return nil, err
	}
	got, err := h.uc.Restore(ctx, org, service, req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RestoreOrganizationResponse{Organization: organizationMessage(&got)}), nil
}

// SetOrganizationPlan assigns a plan to an organization.
func (h *AdminHandler) SetOrganizationPlan(ctx context.Context, req *connect.Request[corev1.SetOrganizationPlanRequest]) (*connect.Response[corev1.SetOrganizationPlanResponse], error) {
	const proc = corev1connect.AdminServiceSetOrganizationPlanProcedure
	org, service, err := h.admit(ctx, proc, req.Msg.GetOrgId())
	if err != nil {
		return nil, err
	}
	got, err := h.uc.SetPlan(ctx, org, service, req.Msg.GetPlan(), req.Msg.GetRequestId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.SetOrganizationPlanResponse{Organization: organizationMessage(&got)}), nil
}

// StaffAuditUseCases reads the audit log across organizations (implemented
// by *audit.Service).
type StaffAuditUseCases interface {
	ListPlatformEvents(ctx context.Context, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error)
}

// WithAudit turns on ListAuditEvents; without it the call answers NOT_FOUND.
// It returns h.
func (h *AdminHandler) WithAudit(uc StaffAuditUseCases) *AdminHandler {
	h.audit = uc
	return h
}

// ListAuditEvents is the staff audit view.
func (h *AdminHandler) ListAuditEvents(ctx context.Context, req *connect.Request[corev1.ListAuditEventsRequest]) (*connect.Response[corev1.ListAuditEventsResponse], error) {
	const proc = corev1connect.AdminServiceListAuditEventsProcedure
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.audit == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	filter := auditFilter(req.Msg.GetFilter())
	if raw := req.Msg.GetOrganizationId(); raw != "" {
		if filter.OrgID, err = model.ParseOrgID(raw); err != nil {
			return nil, identFail(ctx, h.log, proc, err)
		}
	}
	events, err := h.audit.ListPlatformEvents(ctx, filter, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListAuditEventsResponse{
		Events: auditEvents(events.Items), Page: identPageResponse(events.NextCursor),
	}), nil
}
