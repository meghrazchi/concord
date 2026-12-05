package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
)

// AuditUseCases is what the audit handler needs (implemented by
// *audit.Service).
type AuditUseCases interface {
	// RecordEvent appends an event for the principal.
	RecordEvent(ctx context.Context, p model.Principal, in audit.RecordInput) (model.AuditEventID, error)
}

// AuditHandler implements corev1connect.AuditServiceHandler.
type AuditHandler struct {
	uc  AuditUseCases
	log *slog.Logger
}

var _ corev1connect.AuditServiceHandler = (*AuditHandler)(nil)

// NewAuditHandler returns the AuditService handler (log may be nil).
func NewAuditHandler(uc AuditUseCases, log *slog.Logger) *AuditHandler {
	return &AuditHandler{uc: uc, log: orDiscard(log)}
}

// RecordEvent appends an audit event for the authenticated principal. Any
// authenticated principal may record its own actions.
func (h *AuditHandler) RecordEvent(ctx context.Context, req *connect.Request[corev1.RecordEventRequest]) (*connect.Response[corev1.RecordEventResponse], error) {
	const proc = corev1connect.AuditServiceRecordEventProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	d, err := identDuration(m.GetDuration())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	id, err := h.uc.RecordEvent(ctx, p, audit.RecordInput{
		Entry: audit.Entry{
			Action: m.GetAction(), ToolName: m.GetToolName(), ArgsSHA256: m.GetArgsSha256(),
			ResultReason: m.GetResultReason(), Duration: d, RequestID: m.GetRequestId(),
		},
		IdempotencyKey: m.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RecordEventResponse{EventId: string(id)}), nil
}
