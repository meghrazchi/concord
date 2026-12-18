package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
)

// DomainUseCases is what the domain handler needs (implemented by
// *domain.Service).
type DomainUseCases interface {
	// Create registers a domain.
	Create(ctx context.Context, p model.Principal, in domain.CreateInput) (model.Domain, []model.DNSRecord, error)
	// Get returns a domain.
	Get(ctx context.Context, p model.Principal, id string) (model.Domain, error)
	// List lists domains.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.Domain], error)
	// GetDNSPlan returns a domain's records.
	GetDNSPlan(ctx context.Context, p model.Principal, id string) (model.Domain, []model.DNSRecord, error)
	// BIMINotice says why a domain's plan has no BIMI record although it
	// has a logo URL.
	BIMINotice(ctx context.Context, d model.Domain) (string, error)
	// Verify checks a domain's records.
	Verify(ctx context.Context, p model.Principal, id, idempotencyKey string) (model.Domain, []model.DNSCheck, error)
	// Update pauses or resumes a domain.
	Update(ctx context.Context, p model.Principal, id string, update domain.Update) (model.Domain, error)
	// Delete deletes a domain.
	Delete(ctx context.Context, p model.Principal, id string) error
	// RotateDKIM starts a DKIM key rotation.
	RotateDKIM(ctx context.Context, p model.Principal, id, idempotencyKey string) (model.Domain, []model.DKIMKey, []model.DNSRecord, error)
	// OpenDispute opens a dispute of a domain name.
	OpenDispute(ctx context.Context, p model.Principal, in domain.DisputeInput) (model.DomainDispute, model.DNSRecord, error)
}

// DomainHandler implements corev1connect.DomainServiceHandler.
type DomainHandler struct {
	uc  DomainUseCases
	log *slog.Logger
}

var _ corev1connect.DomainServiceHandler = (*DomainHandler)(nil)

// NewDomainHandler returns the DomainService handler (log may be nil).
func NewDomainHandler(uc DomainUseCases, log *slog.Logger) *DomainHandler {
	return &DomainHandler{uc: uc, log: orDiscard(log)}
}

// CreateDomain registers a pending domain and returns its DNS plan.
func (h *DomainHandler) CreateDomain(ctx context.Context, req *connect.Request[corev1.CreateDomainRequest]) (*connect.Response[corev1.CreateDomainResponse], error) {
	const proc = corev1connect.DomainServiceCreateDomainProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, plan, err := h.uc.Create(ctx, p, domain.CreateInput{Name: req.Msg.GetName(), IdempotencyKey: req.Msg.GetIdempotencyKey()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateDomainResponse{Domain: identDomain(&d), Records: identRecords(plan)}), nil
}

// GetDomain returns one domain.
func (h *DomainHandler) GetDomain(ctx context.Context, req *connect.Request[corev1.GetDomainRequest]) (*connect.Response[corev1.GetDomainResponse], error) {
	const proc = corev1connect.DomainServiceGetDomainProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, err := h.uc.Get(ctx, p, req.Msg.GetDomainId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetDomainResponse{Domain: identDomain(&d)}), nil
}

// UpdateDomain pauses or resumes sending from a domain and changes its DKIM
// mode, tracking and BIMI settings.
func (h *DomainHandler) UpdateDomain(ctx context.Context, req *connect.Request[corev1.UpdateDomainRequest]) (*connect.Response[corev1.UpdateDomainResponse], error) {
	const proc = corev1connect.DomainServiceUpdateDomainProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	update := domain.Update{
		Paused: req.Msg.Paused, Tracking: req.Msg.TrackingEnabled,
		BIMI: domain.BIMISettings{LogoURL: req.Msg.BimiLogoUrl, CertificateURL: req.Msg.BimiCertificateUrl},
	}
	if req.Msg.DkimMode != nil {
		mode := modelDKIMMode(req.Msg.GetDkimMode())
		update.DKIMMode = &mode
	}
	d, err := h.uc.Update(ctx, principal, req.Msg.GetDomainId(), update)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.UpdateDomainResponse{Domain: identDomain(&d)}), nil
}

// DeleteDomain deletes a domain and revokes its credentials.
func (h *DomainHandler) DeleteDomain(ctx context.Context, req *connect.Request[corev1.DeleteDomainRequest]) (*connect.Response[corev1.DeleteDomainResponse], error) {
	const proc = corev1connect.DomainServiceDeleteDomainProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.Delete(ctx, p, req.Msg.GetDomainId()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteDomainResponse{}), nil
}

// ListDomains lists the organization's domains.
func (h *DomainHandler) ListDomains(ctx context.Context, req *connect.Request[corev1.ListDomainsRequest]) (*connect.Response[corev1.ListDomainsResponse], error) {
	const proc = corev1connect.DomainServiceListDomainsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, p, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.Domain, len(page.Items))
	for i := range page.Items {
		out[i] = identDomain(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListDomainsResponse{Domains: out, Page: identPageResponse(page.NextCursor)}), nil
}

// GetDNSPlan returns the records to publish.
func (h *DomainHandler) GetDNSPlan(ctx context.Context, req *connect.Request[corev1.GetDNSPlanRequest]) (*connect.Response[corev1.GetDNSPlanResponse], error) {
	const proc = corev1connect.DomainServiceGetDNSPlanProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, plan, err := h.uc.GetDNSPlan(ctx, p, req.Msg.GetDomainId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	bimiNotice, err := h.uc.BIMINotice(ctx, d)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.GetDNSPlanResponse{Domain: identDomain(&d), Records: identRecords(plan), BimiNotice: bimiNotice}), nil
}

// VerifyDomain checks the records now.
func (h *DomainHandler) VerifyDomain(ctx context.Context, req *connect.Request[corev1.VerifyDomainRequest]) (*connect.Response[corev1.VerifyDomainResponse], error) {
	const proc = corev1connect.DomainServiceVerifyDomainProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, checks, err := h.uc.Verify(ctx, p, req.Msg.GetDomainId(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.VerifyDomainResponse{Domain: identDomain(&d), Checks: identChecks(checks)}), nil
}

// RotateDKIM starts a DKIM key rotation now.
func (h *DomainHandler) RotateDKIM(ctx context.Context, req *connect.Request[corev1.RotateDKIMRequest]) (*connect.Response[corev1.RotateDKIMResponse], error) {
	const proc = corev1connect.DomainServiceRotateDKIMProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, keys, plan, err := h.uc.RotateDKIM(ctx, p, req.Msg.GetDomainId(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.DKIMKey, len(keys))
	for i := range keys {
		out[i] = dkimKey(&keys[i])
	}
	return connect.NewResponse(&corev1.RotateDKIMResponse{Domain: identDomain(&d), Keys: out, Records: identRecords(plan)}), nil
}

var dkimKeyStatuses = map[model.DKIMKeyStatus]corev1.DKIMKeyStatus{
	model.DKIMKeyPending: corev1.DKIMKeyStatus_DKIM_KEY_STATUS_PENDING,
	model.DKIMKeyActive:  corev1.DKIMKeyStatus_DKIM_KEY_STATUS_ACTIVE,
	model.DKIMKeyRetired: corev1.DKIMKeyStatus_DKIM_KEY_STATUS_RETIRED,
}

// dkimKey converts a key's public metadata (never key material).
func dkimKey(k *model.DKIMKey) *corev1.DKIMKey {
	return &corev1.DKIMKey{
		Selector: k.Selector, Algorithm: string(k.Algorithm), Status: dkimKeyStatuses[k.Status],
		CreateTime: identTimestamp(k.CreatedAt), ActivateTime: activateTime(k), RetireTime: identTimestamp(k.RetiredAt),
	}
}

// activateTime is when a key that signs or signed started signing (keys
// created before rotation existed sign since they were created).
func activateTime(k *model.DKIMKey) *timestamppb.Timestamp {
	if k.Status == model.DKIMKeyPending {
		return nil
	}
	return identTimestamp(k.ActiveSince())
}

// OpenDomainDispute opens a dispute of a domain name and returns the
// evidence to publish.
func (h *DomainHandler) OpenDomainDispute(ctx context.Context, req *connect.Request[corev1.OpenDomainDisputeRequest]) (*connect.Response[corev1.OpenDomainDisputeResponse], error) {
	const proc = corev1connect.DomainServiceOpenDomainDisputeProcedure
	p, err := RequirePrincipal(ctx, model.ScopeDNSWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	dispute, record, err := h.uc.OpenDispute(ctx, p, domain.DisputeInput{Name: req.Msg.GetName(), Contact: req.Msg.GetContact()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.OpenDomainDisputeResponse{
		Dispute: disputeMessage(&dispute), Record: identRecords([]model.DNSRecord{record})[0],
	}), nil
}

var disputeStatuses = map[model.DisputeStatus]corev1.DomainDisputeStatus{
	model.DisputeOpen:        corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN,
	model.DisputeTransferred: corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_TRANSFERRED,
	model.DisputeRejected:    corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_REJECTED,
}

// disputeMessage converts what an organization may see of a dispute.
func disputeMessage(d *model.DomainDispute) *corev1.DomainDispute {
	return &corev1.DomainDispute{
		Id: string(d.ID), Name: d.Name, Status: disputeStatuses[d.Status],
		CreateTime: identTimestamp(d.CreatedAt), ResolveTime: identTimestamp(d.ResolvedAt),
	}
}
