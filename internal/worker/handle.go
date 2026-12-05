package worker

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// Outcomes recorded in concord_worker_deliveries_total.
const (
	outcomeDone      = "done"      // acknowledged: nothing left to retry
	outcomeGaveUp    = "gave_up"   // acknowledged: the core bounced the rest
	outcomeRetry     = "retry"     // deferred recipients, redelivered later
	outcomeError     = "error"     // core unavailable, redelivered later
	outcomeRejected  = "rejected"  // malformed entry or identifiers: dead-lettered
	outcomeExhausted = "exhausted" // no outcome after the last attempt: dead-lettered
	outcomeShutdown  = "shutdown"  // shutdown interrupted the call: redelivered now
)

// dlqReasonHeader carries why an entry was dead-lettered.
const dlqReasonHeader = "Concord-Dlq-Reason"

// handler processes one queue entry: it asks the core to deliver it and
// acknowledges, delays or terminates the entry by the outcome.
type handler struct {
	lane     mailq.Lane
	core     DeliveryClient
	js       jetstream.JetStream
	cfg      Config
	log      *slog.Logger
	tracer   trace.Tracer
	outcomes metric.Int64Counter
	duration metric.Float64Histogram
}

// backoff returns the redelivery delay after the attempt-th attempt
// (1-based): BackoffMin doubled per attempt, capped at BackoffMax.
func (h *handler) backoff(attempt uint64) time.Duration {
	d := h.cfg.BackoffMin
	for i := uint64(1); i < attempt && d < h.cfg.BackoffMax; i++ {
		d *= 2
	}
	return min(d, h.cfg.BackoffMax)
}

// handle processes msg. callCtx bounds the core call; it is canceled when a
// shutdown runs out of time, and the entry is then redelivered at once.
func (h *handler) handle(callCtx context.Context, msg jetstream.Msg) {
	start := time.Now()
	// Acks and logs must still work after callCtx is canceled.
	ctx := context.WithoutCancel(callCtx)
	outcome := h.process(callCtx, msg)
	attrs := metric.WithAttributes(attribute.String("stream", string(h.lane)), attribute.String("outcome", outcome))
	h.outcomes.Add(ctx, 1, attrs)
	h.duration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attribute.String("stream", string(h.lane))))
}

func (h *handler) process(callCtx context.Context, msg jetstream.Msg) string {
	ctx := context.WithoutCancel(callCtx)
	env, org, ok := h.decode(msg)
	if !ok {
		h.log.WarnContext(ctx, "malformed queue entry", "stream", string(h.lane), "subject_ok", org != "")
		h.deadLetter(ctx, msg, org, outcomeRejected)
		return outcomeRejected
	}
	md, err := msg.Metadata()
	if err != nil {
		h.log.WarnContext(ctx, "queue entry without metadata", "error", err)
		h.nak(ctx, msg, h.cfg.BackoffMin)
		return outcomeError
	}
	attempt := md.NumDelivered
	final := attempt >= uint64(h.cfg.MaxDeliver) //nolint:gosec // MaxDeliver is validated positive
	log := h.log.With("org_id", env.OrgID, "message_id", env.MessageID, "stream", string(h.lane), "attempt", attempt)
	if attempt > h.cfg.lastAttempt() {
		// The last attempt ended without an outcome (worker crash or
		// interrupted call): never leave the entry to age out silently.
		log.ErrorContext(ctx, "delivery attempts exhausted without an outcome from the core; dead-lettering")
		h.deadLetter(ctx, msg, org, outcomeExhausted)
		return outcomeExhausted
	}

	tctx := mailq.ExtractTrace(callCtx, msg.Headers())
	tctx, span := h.tracer.Start(tctx, "worker.deliver", trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attribute.String("concord.org_id", env.OrgID), attribute.String("concord.message_id", env.MessageID),
			attribute.String("concord.stream", string(h.lane)), attribute.Int64("concord.attempt", int64(min(attempt, math.MaxInt64)))))
	defer span.End()

	cctx, cancel := context.WithTimeout(tctx, h.cfg.CallTimeout)
	resp, err := h.core.DeliverMessage(cctx, connect.NewRequest(&corev1.DeliverMessageRequest{
		OrgId: env.OrgID, MessageId: env.MessageID, Attempt: uint32(min(attempt, math.MaxUint32)), FinalAttempt: final,
	}))
	cancel()
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "deliver failed")
		return h.failed(ctx, callCtx, log, msg, org, attempt, final, err)
	}
	r := resp.Msg
	switch {
	case !r.GetRetry():
		h.ack(ctx, log, msg)
		if r.GetGaveUp() {
			return outcomeGaveUp
		}
		return outcomeDone
	case final && attempt >= h.cfg.lastAttempt():
		// The core gives up on final attempts; a retry here is a bug.
		log.ErrorContext(ctx, "core asked to retry the last attempt; dead-lettering")
		h.deadLetter(ctx, msg, org, outcomeExhausted)
		return outcomeExhausted
	case final:
		log.ErrorContext(ctx, "core asked to retry a final attempt; retrying")
		h.nak(ctx, msg, h.backoff(attempt))
		return outcomeRetry
	default:
		h.nak(ctx, msg, h.backoff(attempt))
		return outcomeRetry
	}
}

// failed handles a core error: permanent errors and the last attempt are
// dead-lettered, a shutdown redelivers at once, anything else is retried
// with backoff. A failed final attempt is retried as final: the core has
// not bounced the pending recipients, so the entry must not be dropped
// until it does (or the last attempt has passed).
func (h *handler) failed(ctx, callCtx context.Context, log *slog.Logger, msg jetstream.Msg, org string, attempt uint64, final bool, err error) string {
	switch {
	case callCtx.Err() != nil:
		h.nak(ctx, msg, 0)
		return outcomeShutdown
	case permanent(err):
		log.WarnContext(ctx, "core rejected the queue entry; dead-lettering", "error", err)
		h.deadLetter(ctx, msg, org, outcomeRejected)
		return outcomeRejected
	case attempt >= h.cfg.lastAttempt():
		log.ErrorContext(ctx, "delivery attempts exhausted; dead-lettering", "error", err)
		h.deadLetter(ctx, msg, org, outcomeExhausted)
		return outcomeExhausted
	case final:
		log.WarnContext(ctx, "final delivery attempt failed before the core gave up; retrying", "error", err)
		h.nak(ctx, msg, h.backoff(attempt))
		return outcomeError
	default:
		log.InfoContext(ctx, "delivery attempt failed; retrying", "error", err)
		h.nak(ctx, msg, h.backoff(attempt))
		return outcomeError
	}
}

// permanent reports whether a core error can never succeed on retry.
func permanent(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeInvalidArgument, connect.CodeNotFound:
		return true
	default:
		return false
	}
}

// decode parses and cross-checks the entry: the subject's organization and
// lane must match the envelope. org is the subject's organization ("" when
// the subject is malformed).
func (h *handler) decode(msg jetstream.Msg) (mailq.Envelope, string, bool) {
	org, ok := mailq.OrgFromSubject(h.lane, msg.Subject())
	if !ok {
		return mailq.Envelope{}, "", false
	}
	env, err := mailq.Unmarshal(msg.Data())
	if err != nil || env.OrgID != org || env.Lane != h.lane {
		return mailq.Envelope{}, org, false
	}
	return env, org, true
}

func (h *handler) ack(ctx context.Context, log *slog.Logger, msg jetstream.Msg) {
	if err := msg.Ack(); err != nil {
		// The entry is redelivered after AckWait; delivery is idempotent.
		log.WarnContext(ctx, "queue ack failed", "error", err)
	}
}

func (h *handler) nak(ctx context.Context, msg jetstream.Msg, delay time.Duration) {
	var err error
	if delay <= 0 {
		err = msg.Nak()
	} else {
		err = msg.NakWithDelay(delay)
	}
	if err != nil {
		h.log.WarnContext(ctx, "queue nak failed", "stream", string(h.lane), "error", err)
	}
}

// deadLetter copies the entry to CONCORD_DLQ and terminates it so it is
// never redelivered. When the copy fails the entry is redelivered instead,
// so it is never lost.
func (h *handler) deadLetter(ctx context.Context, msg jetstream.Msg, org, reason string) {
	if org == "" {
		org = "unknown"
	}
	dlq := nats.NewMsg(mailq.DLQSubject(h.lane, org))
	dlq.Data = msg.Data()
	dlq.Header.Set(dlqReasonHeader, reason)
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_, err := h.js.PublishMsg(pctx, dlq, jetstream.WithExpectStream(mailq.StreamDLQ))
	cancel()
	if err != nil {
		// Never drop an entry that is not in the DLQ: try again later.
		h.log.ErrorContext(ctx, "dead-letter publish failed; redelivering", "stream", string(h.lane), "error", err)
		h.nak(ctx, msg, h.cfg.BackoffMin)
		return
	}
	if err := msg.Term(); err != nil && !errors.Is(err, nats.ErrMsgAlreadyAckd) {
		h.log.WarnContext(ctx, "queue term failed", "stream", string(h.lane), "error", err)
	}
}
