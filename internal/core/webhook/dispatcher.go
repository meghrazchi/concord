package webhook

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	sig "github.com/meghrazchi/concord/pkg/webhook"
)

// Delivery headers besides the signature and event ID (pkg/webhook).
const (
	// EventTypeHeader carries the event type.
	EventTypeHeader = "X-Concord-Event-Type"
	// DeliveryIDHeader carries the delivery ID (differs between replays).
	DeliveryIDHeader = "X-Concord-Delivery-Id"
	// UserAgent identifies the sender.
	UserAgent = "Concord-Webhooks/1"
)

// DisabledReason is recorded on an endpoint disabled for failing.
const DisabledReason = "deliveries failed for 72 hours"

// Defaults of DispatcherConfig (docs/API.md §5).
const (
	DefaultTimeout      = 10 * time.Second
	DefaultLease        = time.Minute
	DefaultBatchSize    = 32
	DefaultConcurrency  = 8
	DefaultPollInterval = 2 * time.Second
	DefaultMaxAge       = 72 * time.Hour
	DefaultDisableAfter = 72 * time.Hour
)

// DefaultSchedule is the wait after the 1st, 2nd, ... failed attempt; the
// last value repeats until MaxAge.
var DefaultSchedule = []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute, time.Hour, 6 * time.Hour}

// DispatcherConfig tunes the dispatcher; zero values take the defaults.
type DispatcherConfig struct {
	// Timeout bounds one POST (the receiver must answer within it).
	Timeout time.Duration
	// Lease hides a claimed delivery from other dispatchers; it must exceed
	// Timeout (otherwise 2 x Timeout is used).
	Lease time.Duration
	// BatchSize is the number of deliveries claimed at once (capped at
	// Concurrency so each starts inside its lease).
	BatchSize int
	// Concurrency bounds the requests in flight.
	Concurrency int
	// PollInterval is the idle wait between claims (Wake ends it early).
	PollInterval time.Duration
	// Schedule is the retry schedule.
	Schedule []time.Duration
	// MaxAge moves a delivery still failing this long after its creation
	// to the dead-letter queue.
	MaxAge time.Duration
	// DisableAfter disables an endpoint whose deliveries kept failing this
	// long.
	DisableAfter time.Duration
}

func (c DispatcherConfig) withDefaults() DispatcherConfig {
	pick := func(v, def time.Duration) time.Duration {
		if v <= 0 {
			return def
		}
		return v
	}
	c.Timeout = pick(c.Timeout, DefaultTimeout)
	c.Lease = pick(c.Lease, DefaultLease)
	if c.Lease <= c.Timeout {
		c.Lease = 2 * c.Timeout
	}
	c.PollInterval = pick(c.PollInterval, DefaultPollInterval)
	c.MaxAge = pick(c.MaxAge, DefaultMaxAge)
	c.DisableAfter = pick(c.DisableAfter, DefaultDisableAfter)
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultBatchSize
	}
	c.BatchSize = min(c.BatchSize, c.Concurrency)
	if len(c.Schedule) == 0 {
		c.Schedule = DefaultSchedule
	}
	return c
}

// DispatcherDeps are the dispatcher's dependencies; all but Meter are
// required.
type DispatcherDeps struct {
	// Webhooks claims and completes deliveries and reads endpoints.
	Webhooks ports.WebhookStore
	// Keys opens signing secrets.
	Keys ports.KeyManager
	// Poster sends the requests (SSRF-safe driver in production).
	Poster ports.WebhookPoster
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs (never URLs, secrets or payloads).
	Logger *slog.Logger
	// Meter records outcomes; optional.
	Meter metric.Meter
}

// Outcomes recorded in concord_webhook_deliveries_total.
const (
	outcomeDelivered = "delivered"
	outcomeRetry     = "retry"
	outcomeDLQ       = "dlq"
	outcomeDisabled  = "endpoint_disabled"
	outcomeGone      = "endpoint_deleted"
	outcomeLeaseLost = "lease_lost"
	outcomeError     = "error"
)

// Dispatcher delivers due webhook deliveries. Its owner runs Run in one
// goroutine and may call Wake from any goroutine.
type Dispatcher struct {
	d        DispatcherDeps
	cfg      DispatcherConfig
	wake     chan struct{}
	outcomes metric.Int64Counter
}

// NewDispatcher validates deps and returns a dispatcher.
func NewDispatcher(deps DispatcherDeps, cfg DispatcherConfig) (*Dispatcher, error) {
	if deps.Webhooks == nil || deps.Keys == nil || deps.Poster == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("webhook: dispatcher: every dependency except Meter is required")
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("webhook")
	}
	outcomes, err := meter.Int64Counter("concord_webhook_deliveries_total",
		metric.WithDescription("Webhook delivery attempts by outcome."))
	if err != nil {
		return nil, fmt.Errorf("webhook: metrics: %w", err)
	}
	return &Dispatcher{d: deps, cfg: cfg.withDefaults(), wake: make(chan struct{}, 1), outcomes: outcomes}, nil
}

// Wake asks the dispatcher to claim right away. It never blocks.
func (r *Dispatcher) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Backoff returns the wait after the attempt-th failed attempt (1-based).
func (r *Dispatcher) Backoff(attempt int) time.Duration {
	i := min(max(attempt, 1), len(r.cfg.Schedule)) - 1
	return r.cfg.Schedule[i]
}

// Run claims and delivers until ctx ends, then returns nil after the batch
// in flight has finished.
func (r *Dispatcher) Run(ctx context.Context) error {
	timer := time.NewTimer(r.cfg.PollInterval)
	defer timer.Stop()
	for {
		n, err := r.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.d.Logger.WarnContext(ctx, "webhook claim failed", "error", err)
		}
		if err == nil && n == r.cfg.BatchSize {
			continue
		}
		timer.Reset(r.cfg.PollInterval)
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
		case <-timer.C:
		}
	}
}

// RunOnce claims one batch, delivers it with bounded concurrency and
// returns the number of deliveries claimed.
func (r *Dispatcher) RunOnce(ctx context.Context) (int, error) {
	claimed, err := r.d.Webhooks.ClaimWebhookDeliveries(ctx, r.d.Clock.Now(), r.cfg.Lease, r.cfg.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("webhook: claim: %w", err)
	}
	var wg sync.WaitGroup
	for i := range claimed {
		wg.Go(func() { r.process(ctx, &claimed[i]) })
	}
	wg.Wait()
	return len(claimed), nil
}

func (r *Dispatcher) record(ctx context.Context, outcome string) {
	r.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// prepareBudget bounds the endpoint lookup and the secret decryption, so
// that they, the POST (Timeout) and the completion fit in the lease.
func (r *Dispatcher) prepareBudget() time.Duration { return (r.cfg.Lease - r.cfg.Timeout) / 2 }

// prepare loads the delivery's endpoint and opens its signing secret within
// prepareBudget. It records the outcome and returns ok=false when the
// delivery must not be posted.
func (r *Dispatcher) prepare(ctx context.Context, log *slog.Logger, delivery *model.WebhookDelivery) (model.WebhookEndpoint, []byte, bool) {
	lookupCtx, cancel := context.WithTimeout(ctx, r.prepareBudget())
	defer cancel()
	endpoint, err := r.d.Webhooks.GetWebhookEndpoint(lookupCtx, delivery.OrgID, delivery.EndpointID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		r.record(ctx, outcomeGone) // deleted with its deliveries
		return endpoint, nil, false
	case err != nil:
		log.WarnContext(ctx, "webhook endpoint lookup failed; retrying when the lease ends", "error", err)
		r.record(ctx, outcomeError)
		return endpoint, nil, false
	case !endpoint.Active:
		if r.complete(ctx, log, delivery, model.WebhookResult{Status: model.WebhookDLQ}) {
			r.record(ctx, outcomeDisabled)
		}
		return endpoint, nil, false
	}
	secret, err := r.d.Keys.Decrypt(lookupCtx, endpoint.SecretSealed, SecretAAD(delivery.OrgID, endpoint.ID))
	if err != nil {
		log.ErrorContext(ctx, "opening the webhook signing secret failed", "error", err)
		r.complete(ctx, log, delivery, r.failure(delivery, 0))
		r.record(ctx, outcomeError)
		return endpoint, nil, false
	}
	return endpoint, secret, true
}

func (r *Dispatcher) process(ctx context.Context, delivery *model.WebhookDelivery) {
	log := r.d.Logger.With("org_id", string(delivery.OrgID), "endpoint_id", string(delivery.EndpointID),
		"delivery_id", string(delivery.ID), "attempts", delivery.Attempts)
	endpoint, secret, ok := r.prepare(ctx, log, delivery)
	if !ok {
		return
	}
	code, ok := r.post(ctx, log, &endpoint, delivery, secret)
	result := model.WebhookResult{Status: model.WebhookDelivered, HTTPCode: code}
	if !ok {
		result = r.failure(delivery, code)
	}
	if !r.complete(ctx, log, delivery, result) {
		// Another dispatcher holds the delivery now (or it is gone): its
		// result, not this late one, counts for the endpoint's health.
		return
	}
	switch result.Status {
	case model.WebhookDelivered:
		r.record(ctx, outcomeDelivered)
	case model.WebhookDLQ:
		r.record(ctx, outcomeDLQ)
	default:
		r.record(ctx, outcomeRetry)
	}
	health, err := r.d.Webhooks.RecordWebhookEndpointHealth(ctx, delivery.OrgID, endpoint.ID, ok, r.d.Clock.Now(), r.cfg.DisableAfter, DisabledReason)
	switch {
	case err != nil:
		log.WarnContext(ctx, "recording webhook endpoint health failed", "error", err)
	case endpoint.Active && !health.Active:
		log.WarnContext(ctx, "webhook endpoint disabled after failing", "failing_since", health.FailingSince)
	}
}

// post signs and sends one delivery and reports the HTTP status (0 when no
// response arrived) and whether it was a 2xx.
func (r *Dispatcher) post(ctx context.Context, log *slog.Logger, endpoint *model.WebhookEndpoint, delivery *model.WebhookDelivery, secret []byte) (int, bool) {
	now := r.d.Clock.Now()
	postCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()
	resp, err := r.d.Poster.Post(postCtx, ports.WebhookRequest{
		URL: endpoint.URL,
		Headers: map[string]string{
			"Content-Type":      "application/json",
			"User-Agent":        UserAgent,
			sig.SignatureHeader: sig.Sign(secret, delivery.Payload, now),
			sig.EventIDHeader:   string(delivery.EventID),
			EventTypeHeader:     string(delivery.EventType),
			DeliveryIDHeader:    string(delivery.ID),
		},
		Body: delivery.Payload,
	})
	if err != nil {
		log.InfoContext(ctx, "webhook delivery failed", "error", err)
		return 0, false
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		log.InfoContext(ctx, "webhook endpoint refused the delivery", "status", strconv.Itoa(resp.StatusCode))
		return resp.StatusCode, false
	}
	return resp.StatusCode, true
}

// failure schedules the next attempt, or dead-letters a delivery older than
// MaxAge. The last attempt happens at MaxAge at the latest.
func (r *Dispatcher) failure(delivery *model.WebhookDelivery, code int) model.WebhookResult {
	now := r.d.Clock.Now()
	deadline := delivery.CreatedAt.Add(r.cfg.MaxAge)
	if !now.Before(deadline) {
		return model.WebhookResult{Status: model.WebhookDLQ, HTTPCode: code}
	}
	next := now.Add(r.Backoff(delivery.Attempts))
	if next.After(deadline) {
		next = deadline
	}
	return model.WebhookResult{Status: model.WebhookRetrying, HTTPCode: code, NextRetryAt: next}
}

// complete records result for the claim of delivery and reports whether it was
// applied. A completion refused because the claim was lost (the lease
// expired and another dispatcher claimed the delivery, or it was deleted)
// is not an error. When recording fails the lease still ends, so the
// delivery is attempted again; complete then reports true, because this
// attempt's outcome is still the latest.
func (r *Dispatcher) complete(ctx context.Context, log *slog.Logger, delivery *model.WebhookDelivery, result model.WebhookResult) bool {
	result.Attempt = delivery.Attempts
	_, err := r.d.Webhooks.CompleteWebhookDelivery(ctx, delivery.OrgID, delivery.ID, result)
	switch {
	case errors.Is(err, model.ErrNotFound):
		log.InfoContext(ctx, "webhook delivery claim lost; its outcome is discarded")
		r.record(ctx, outcomeLeaseLost)
		return false
	case err != nil:
		log.WarnContext(ctx, "recording the webhook delivery outcome failed", "error", err)
	}
	return true
}
