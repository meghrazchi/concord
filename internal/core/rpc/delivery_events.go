package rpc

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	"github.com/meghrazchi/concord/internal/core/model"
)

// DeliveryResultUseCases is what the delivery-event handler needs
// (implemented by *deliveryresult.Service).
type DeliveryResultUseCases interface {
	// Record records a batch of MTA results.
	Record(ctx context.Context, results []deliveryresult.Result) (deliveryresult.Summary, error)
}

// DeliveryEventHandler implements corev1connect.DeliveryEventServiceHandler.
// It is mounted behind the service interceptor, never the tenant one.
type DeliveryEventHandler struct {
	uc  DeliveryResultUseCases
	log *slog.Logger
}

var _ corev1connect.DeliveryEventServiceHandler = (*DeliveryEventHandler)(nil)

// NewDeliveryEventHandler returns the DeliveryEventService handler (log may
// be nil).
func NewDeliveryEventHandler(uc DeliveryResultUseCases, log *slog.Logger) *DeliveryEventHandler {
	return &DeliveryEventHandler{uc: uc, log: orDiscard(log)}
}

var resultKinds = map[corev1.DeliveryResultKind]deliveryresult.Kind{
	corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_DELIVERED:         deliveryresult.KindDelivered,
	corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_TRANSIENT_FAILURE: deliveryresult.KindTransientFailure,
	corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_BOUNCE:            deliveryresult.KindBounce,
	corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_EXPIRATION:        deliveryresult.KindExpiration,
	corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_FEEDBACK:          deliveryresult.KindFeedback,
}

// maxSMTPCode bounds DeliveryResult.smtp_code (larger values are dropped).
const maxSMTPCode = 999

// RecordDeliveryResults records MTA results for a service principal.
func (h *DeliveryEventHandler) RecordDeliveryResults(ctx context.Context, req *connect.Request[corev1.RecordDeliveryResultsRequest]) (*connect.Response[corev1.RecordDeliveryResultsResponse], error) {
	const proc = corev1connect.DeliveryEventServiceRecordDeliveryResultsProcedure
	if _, err := RequireServicePrincipal(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	in := req.Msg.GetResults()
	if len(in) > deliveryresult.MaxBatch {
		return nil, identFail(ctx, h.log, proc, model.Invalid("results", "at most 500 results per batch"))
	}
	out := make([]deliveryresult.Result, len(in))
	for i, result := range in {
		code := int(result.GetSmtpCode())
		if code > maxSMTPCode {
			code = 0
		}
		var at time.Time
		if ts := result.GetOccurTime(); ts != nil && ts.IsValid() {
			at = ts.AsTime()
		}
		out[i] = deliveryresult.Result{
			EventKey: result.GetEventKey(), Kind: resultKinds[result.GetKind()], ReturnPath: result.GetReturnPath(),
			Recipient: result.GetRecipient(), SMTPCode: code, Enhanced: result.GetEnhancedStatus(),
			Diagnostic: result.GetDiagnostic(), FeedbackType: result.GetFeedbackType(), OccurredAt: at,
		}
	}
	sum, err := h.uc.Record(ctx, out)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.RecordDeliveryResultsResponse{
		Recorded: uint32(sum.Recorded), Rejected: uint32(sum.Rejected), Ignored: uint32(sum.Ignored), //nolint:gosec // G115: bounded by MaxBatch
	}), nil
}
