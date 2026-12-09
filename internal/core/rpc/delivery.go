package rpc

import (
	"context"
	"log/slog"
	"math"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// WorkerService is the service principal allowed to call DeliveryService.
const WorkerService = "concord-worker"

// DeliveryAttempt is one queue delivery attempt.
type DeliveryAttempt struct {
	// Number is the queue's attempt counter, starting at 1.
	Number int
	// Final is set when the queue will not retry.
	Final bool
}

// DeliveryResult is the outcome of one attempt.
type DeliveryResult struct {
	// Sent, Delivered, Deferred, Bounced and Complained count the recorded
	// events by type.
	Sent, Delivered, Deferred, Bounced, Complained int
	// Retry asks the queue to retry later.
	Retry bool
	// GaveUp reports that pending recipients were bounced.
	GaveUp bool
}

// DeliveryUseCase runs one delivery attempt (adapted from
// *delivery.Dispatcher by the composition root).
type DeliveryUseCase interface {
	// Deliver attempts the pending recipients of one message.
	Deliver(ctx context.Context, orgID model.OrgID, id model.MessageID, a DeliveryAttempt) (DeliveryResult, error)
}

// DeliveryHandler implements corev1connect.DeliveryServiceHandler.
type DeliveryHandler struct {
	uc  DeliveryUseCase
	log *slog.Logger
}

var _ corev1connect.DeliveryServiceHandler = (*DeliveryHandler)(nil)

// NewDeliveryHandler returns the DeliveryService handler (log may be nil).
func NewDeliveryHandler(uc DeliveryUseCase, log *slog.Logger) *DeliveryHandler {
	return &DeliveryHandler{uc: uc, log: orDiscard(log)}
}

// DeliverMessage runs one delivery attempt for the worker.
func (h *DeliveryHandler) DeliverMessage(ctx context.Context, req *connect.Request[corev1.DeliverMessageRequest]) (*connect.Response[corev1.DeliverMessageResponse], error) {
	const proc = corev1connect.DeliveryServiceDeliverMessageProcedure
	// Defense in depth: the service interceptor is the only one that sets
	// the service principal, so a tenant key never reaches the use case
	// even if the service were mounted behind the tenant interceptor.
	svc, err := RequireServicePrincipal(ctx)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if svc.Name != WorkerService {
		return nil, identFail(ctx, h.log, proc, model.ErrPermissionDenied)
	}
	in := req.Msg
	orgID, err := model.ParseOrgID(in.GetOrgId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	id, err := model.ParseMessageID(in.GetMessageId())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	attempt := int(min(in.GetAttempt(), math.MaxInt32))
	// Never run past the bound the route is served for (the worker sets a
	// shorter deadline; a caller without one is capped here).
	ctx, cancel := context.WithTimeout(ctx, mailq.MaxDeliverCallTimeout)
	defer cancel()
	res, err := h.uc.Deliver(ctx, orgID, id, DeliveryAttempt{Number: attempt, Final: in.GetFinalAttempt()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeliverMessageResponse{
		Outcomes: &corev1.RecipientOutcomes{
			Sent: count(res.Sent), Delivered: count(res.Delivered), Deferred: count(res.Deferred),
			Bounced: count(res.Bounced), Complained: count(res.Complained),
		},
		Retry: res.Retry, GaveUp: res.GaveUp,
	}), nil
}

// count converts a non-negative count to the wire type.
func count(n int) uint32 {
	if n <= 0 {
		return 0
	}
	return uint32(min(n, math.MaxUint32))
}
