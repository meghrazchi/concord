package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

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
	// ListEvents lists the principal's organization's events (audit:read).
	ListEvents(ctx context.Context, p model.Principal, filter model.AuditFilter, page model.PageRequest) (model.Page[model.AuditEvent], error)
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

// ListEvents returns the organization's audit log (audit:read).
func (h *AuditHandler) ListEvents(ctx context.Context, req *connect.Request[corev1.ListEventsRequest]) (*connect.Response[corev1.ListEventsResponse], error) {
	const proc = corev1connect.AuditServiceListEventsProcedure
	p, err := RequirePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	events, err := h.uc.ListEvents(ctx, p, auditFilter(req.Msg.GetFilter()), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ListEventsResponse{
		Events: auditEvents(events.Items), Page: identPageResponse(events.NextCursor),
	}), nil
}

func auditFilter(f *corev1.AuditFilter) model.AuditFilter {
	return model.AuditFilter{
		ActorType: model.ActorType(f.GetActorType()), ActorID: f.GetActorId(), Action: f.GetAction(),
		From: optionalInstant(f.GetFromTime()), To: optionalInstant(f.GetToTime()),
	}
}

// optionalInstant is the time of t, or the zero time when unset.
func optionalInstant(t *timestamppb.Timestamp) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.AsTime()
}

func auditEvents(events []model.AuditEvent) []*corev1.AuditEvent {
	out := make([]*corev1.AuditEvent, len(events))
	for i := range events {
		e := &events[i]
		out[i] = &corev1.AuditEvent{
			Id: string(e.ID), OrganizationId: string(e.OrgID), ActorType: string(e.ActorType), ActorId: e.ActorID,
			Action: e.Action, ToolName: e.ToolName, ArgsSha256: e.ArgsSHA256, ResultReason: e.ResultReason,
			Duration: durationpb.New(e.Duration), RequestId: e.RequestID, OccurTime: identTimestamp(e.OccurredAt),
		}
	}
	return out
}
