package rpc

import (
	"context"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
)

// PurgedOrganizationUseCases is what the purged-organization cleanup calls
// of InboxSyncService need (implemented by *inbox.Service).
type PurgedOrganizationUseCases interface {
	ListPurgedOrganizations(ctx context.Context) ([]model.OrgID, error)
	CompleteOrganizationCleanup(ctx context.Context, orgID string) (bool, error)
}

// ListPurgedOrganizations implements InboxSyncServiceHandler.
func (h *InboxHandler) ListPurgedOrganizations(ctx context.Context, _ *connect.Request[corev1.ListPurgedOrganizationsRequest]) (*connect.Response[corev1.ListPurgedOrganizationsResponse], error) {
	const proc = corev1connect.InboxSyncServiceListPurgedOrganizationsProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	ids, err := h.uc.ListPurgedOrganizations(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return connect.NewResponse(&corev1.ListPurgedOrganizationsResponse{OrgIds: out}), nil
}

// CompleteOrganizationCleanup implements InboxSyncServiceHandler.
func (h *InboxHandler) CompleteOrganizationCleanup(ctx context.Context, req *connect.Request[corev1.CompleteOrganizationCleanupRequest]) (*connect.Response[corev1.CompleteOrganizationCleanupResponse], error) {
	const proc = corev1connect.InboxSyncServiceCompleteOrganizationCleanupProcedure
	if err := requireInbox(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	applied, err := h.uc.CompleteOrganizationCleanup(ctx, req.Msg.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CompleteOrganizationCleanupResponse{Applied: applied}), nil
}
