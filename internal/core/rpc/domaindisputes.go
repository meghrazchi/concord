package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// StaffDisputeUseCases is what the domain dispute RPCs of AdminService need
// (implemented by *domain.Service).
type StaffDisputeUseCases interface {
	// ListDisputes pages the disputes of every organization, oldest first.
	ListDisputes(ctx context.Context, staff settings.Staff, status model.DisputeStatus, after model.DisputeID, limit int) ([]model.DomainDispute, model.DisputeID, error)
	// GetDispute returns one dispute with the live evidence.
	GetDispute(ctx context.Context, staff settings.Staff, id model.DisputeID) (domain.DisputeView, error)
	// ResolveDispute records a staff decision.
	ResolveDispute(ctx context.Context, staff settings.Staff, in domain.ResolveInput) (model.DomainDispute, error)
}

var _ StaffDisputeUseCases = (*domain.Service)(nil)

// WithDomainDisputes turns on the domain dispute RPCs (ListDomainDisputes,
// GetDomainDispute and ResolveDomainDispute); without it they answer
// NOT_FOUND. It returns h.
func (h *AdminHandler) WithDomainDisputes(uc StaffDisputeUseCases) *AdminHandler {
	h.disputes = uc
	return h
}

// admitDisputeStaff admits the admin service and names the staff acting for
// it. Until the platform_staff table of ADR-026 exists the admin service
// token is the staff admin role.
func (h *AdminHandler) admitDisputeStaff(ctx context.Context, proc, staffID string) (settings.Staff, error) {
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.disputes == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return settings.Staff{}, identFail(ctx, h.log, proc, err)
	}
	return settings.Staff{ID: staffID, Role: settings.StaffAdmin}, nil
}

var disputeEvidence = map[domain.Evidence]corev1.DisputeEvidence{
	domain.EvidenceVerified:    corev1.DisputeEvidence_DISPUTE_EVIDENCE_VERIFIED,
	domain.EvidenceMissing:     corev1.DisputeEvidence_DISPUTE_EVIDENCE_MISSING,
	domain.EvidenceUnavailable: corev1.DisputeEvidence_DISPUTE_EVIDENCE_UNAVAILABLE,
}

func staffDisputeMessage(d *model.DomainDispute) *corev1.StaffDomainDispute {
	return &corev1.StaffDomainDispute{
		Dispute: disputeMessage(d), OrgId: string(d.OrgID), Contact: d.Contact,
		ResolvedBy: d.ResolvedBy, Reason: d.Reason, Ticket: d.Ticket,
	}
}

// ListDomainDisputes lists the disputes of every organization.
func (h *AdminHandler) ListDomainDisputes(ctx context.Context, req *connect.Request[corev1.ListDomainDisputesRequest]) (*connect.Response[corev1.ListDomainDisputesResponse], error) {
	const proc = corev1connect.AdminServiceListDomainDisputesProcedure
	msg := req.Msg
	staff, err := h.admitDisputeStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	var status model.DisputeStatus
	for name, protoStatus := range disputeStatuses {
		if protoStatus == msg.GetStatus() {
			status = name
		}
	}
	rows, next, err := h.disputes.ListDisputes(ctx, staff, status, model.DisputeID(msg.GetPageToken()), int(msg.GetPageSize()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.StaffDomainDispute, len(rows))
	for i := range rows {
		out[i] = staffDisputeMessage(&rows[i])
	}
	return connect.NewResponse(&corev1.ListDomainDisputesResponse{Disputes: out, NextPageToken: string(next)}), nil
}

// GetDomainDispute returns one dispute with its evidence.
func (h *AdminHandler) GetDomainDispute(ctx context.Context, req *connect.Request[corev1.GetDomainDisputeRequest]) (*connect.Response[corev1.GetDomainDisputeResponse], error) {
	const proc = corev1connect.AdminServiceGetDomainDisputeProcedure
	staff, err := h.admitDisputeStaff(ctx, proc, req.Msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	id, err := model.ParseDisputeID(req.Msg.GetDisputeId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	view, err := h.disputes.GetDispute(ctx, staff, id)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := &corev1.GetDomainDisputeResponse{
		Dispute: staffDisputeMessage(&view.Dispute), DomainExists: view.DomainExists, DomainVerified: view.DomainVerified,
		OwnerOrgId: string(view.OwnerOrgID), OpenerEvidence: disputeEvidence[view.OpenerEvidence], OwnerEvidence: disputeEvidence[view.OwnerEvidence],
	}
	if view.DomainExists {
		out.DomainStatus = domainStatuses[view.DomainStatus]
	}
	return connect.NewResponse(out), nil
}

// ResolveDomainDispute records a staff decision.
func (h *AdminHandler) ResolveDomainDispute(ctx context.Context, req *connect.Request[corev1.ResolveDomainDisputeRequest]) (*connect.Response[corev1.ResolveDomainDisputeResponse], error) {
	const proc = corev1connect.AdminServiceResolveDomainDisputeProcedure
	msg := req.Msg
	staff, err := h.admitDisputeStaff(ctx, proc, msg.GetStaffId())
	if err != nil {
		return nil, err
	}
	id, err := model.ParseDisputeID(msg.GetDisputeId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	var decision model.DisputeDecision
	switch msg.GetDecision() {
	case corev1.DisputeDecision_DISPUTE_DECISION_TRANSFER:
		decision = model.DecisionTransfer
	case corev1.DisputeDecision_DISPUTE_DECISION_REJECT:
		decision = model.DecisionReject
	case corev1.DisputeDecision_DISPUTE_DECISION_UNSPECIFIED:
	}
	resolved, err := h.disputes.ResolveDispute(ctx, staff, domain.ResolveInput{DisputeID: id, Decision: decision, Reason: msg.GetReason(), Ticket: msg.GetTicket()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ResolveDomainDisputeResponse{Dispute: staffDisputeMessage(&resolved)}), nil
}
