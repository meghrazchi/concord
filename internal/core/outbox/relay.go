// Package outbox implements the transactional-outbox relay (ADR-010): a
// background loop that claims outbox entries written by the intake
// transaction, hands them to the ports.Dispatcher and acknowledges them. A
// failed dispatch keeps the entry and reschedules it with exponential backoff
// by attempt; after MaxAttempts the remaining recipients are bounced and the
// entry is acknowledged.
//
// Backoff needs a store that can move an entry's lease forward while keeping
// its attempt count (Rescheduler). The ports.OutboxStore contract has no such
// method yet, so the relay uses it only when the store offers it; otherwise a
// failed entry keeps its claim lease and is retried when that lease ends.
// Claim increments Attempts in every driver, so the give-up after MaxAttempts
// works either way.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults for Config.
const (
	DefaultLease        = 2 * time.Minute
	DefaultBatchSize    = 16
	DefaultConcurrency  = 4
	DefaultPollInterval = 5 * time.Second
	DefaultMaxAttempts  = 8
	DefaultBaseBackoff  = 30 * time.Second
	DefaultMaxBackoff   = time.Hour
)

// Config tunes the relay.
type Config struct {
	// Lease is how long a claimed entry is hidden from other relays; it must
	// exceed DispatchTimeout.
	Lease time.Duration
	// BatchSize is the number of entries claimed at once. It is capped at
	// Concurrency so every claimed entry starts right away, well inside its
	// lease.
	BatchSize int
	// Concurrency bounds the dispatches running at the same time.
	Concurrency int
	// PollInterval is the idle wait between claims (Wake ends it early).
	PollInterval time.Duration
	// MaxAttempts is the number of attempts before giving up.
	MaxAttempts int
	// BaseBackoff is the wait after the first failure; it doubles per
	// attempt up to MaxBackoff.
	BaseBackoff time.Duration
	// MaxBackoff caps the wait.
	MaxBackoff time.Duration
	// DispatchTimeout bounds one dispatch; <= 0 or >= Lease means Lease/2.
	// A dispatch never runs past its entry's lease either.
	DispatchTimeout time.Duration
}

func (c Config) withDefaults() Config {
	pick := func(v, def time.Duration) time.Duration {
		if v <= 0 {
			return def
		}
		return v
	}
	c.Lease = pick(c.Lease, DefaultLease)
	c.PollInterval = pick(c.PollInterval, DefaultPollInterval)
	c.BaseBackoff = pick(c.BaseBackoff, DefaultBaseBackoff)
	c.MaxBackoff = pick(c.MaxBackoff, DefaultMaxBackoff)
	if c.DispatchTimeout <= 0 || c.DispatchTimeout >= c.Lease {
		c.DispatchTimeout = c.Lease / 2
	}
	if c.BatchSize <= 0 {
		c.BatchSize = DefaultBatchSize
	}
	if c.Concurrency <= 0 {
		c.Concurrency = DefaultConcurrency
	}
	// A claimed entry waiting for a free slot could outlive its lease and be
	// claimed by another relay, so never claim more than can run at once.
	c.BatchSize = min(c.BatchSize, c.Concurrency)
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	return c
}

// Rescheduler is an optional OutboxStore extension: it hides an entry until
// notBefore while keeping its Attempts. Errors: ErrNotFound.
type Rescheduler interface {
	// Reschedule sets the entry's LeaseUntil to notBefore.
	Reschedule(ctx context.Context, orgID model.OrgID, messageID model.MessageID, notBefore time.Time) error
}

// Deps are the relay's dependencies; all but Meter are required.
type Deps struct {
	// Outbox claims and acknowledges entries. When it also implements
	// Rescheduler, failed entries are retried with exponential backoff.
	Outbox ports.OutboxStore
	// Transactor records final bounces atomically.
	Transactor ports.Transactor
	// Dispatcher delivers or enqueues messages.
	Dispatcher ports.Dispatcher
	// IDs generates event IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs.
	Logger *slog.Logger
	// Meter records dispatch outcomes; optional (nil records nothing).
	Meter metric.Meter
}

// Dispatch outcomes recorded in concord_outbox_dispatches_total.
const (
	outcomeSent      = "sent"
	outcomeRetry     = "retry"
	outcomePermanent = "gave_up_permanent"
	outcomeExhausted = "gave_up_exhausted"
	outcomeExpired   = "lease_expired"
)

// Relay is the outbox relay. Its owner runs Run in one goroutine and may
// call Wake from any goroutine.
type Relay struct {
	d        Deps
	cfg      Config
	wake     chan struct{}
	outcomes metric.Int64Counter
}

// New validates deps and returns a relay.
func New(deps Deps, cfg Config) (*Relay, error) {
	if deps.Outbox == nil || deps.Transactor == nil || deps.Dispatcher == nil || deps.IDs == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("outbox: every dependency is required")
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("outbox")
	}
	outcomes, err := meter.Int64Counter("concord_outbox_dispatches_total",
		metric.WithDescription("Outbox dispatch attempts by outcome."))
	if err != nil {
		return nil, fmt.Errorf("outbox: metrics: %w", err)
	}
	return &Relay{d: deps, cfg: cfg.withDefaults(), wake: make(chan struct{}, 1), outcomes: outcomes}, nil
}

// Wake asks the relay to claim right away (for example after an intake
// commit). It never blocks.
func (r *Relay) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Backoff returns the wait after the attempt-th failed attempt (1-based).
func (r *Relay) Backoff(attempt int) time.Duration {
	d := r.cfg.BaseBackoff
	for i := 1; i < attempt && d < r.cfg.MaxBackoff; i++ {
		d *= 2
	}
	return min(d, r.cfg.MaxBackoff)
}

// Run claims and dispatches entries until ctx ends, then returns nil after
// the batch in flight has finished.
func (r *Relay) Run(ctx context.Context) error {
	timer := time.NewTimer(r.cfg.PollInterval)
	defer timer.Stop()
	for {
		n, err := r.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.d.Logger.WarnContext(ctx, "outbox claim failed", "error", err)
		}
		if err == nil && n == r.cfg.BatchSize {
			continue // more work is likely waiting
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

// RunOnce claims one batch, processes it with bounded concurrency and
// returns the number of entries claimed.
func (r *Relay) RunOnce(ctx context.Context) (int, error) {
	entries, err := r.d.Outbox.Claim(ctx, r.d.Clock.Now(), r.cfg.Lease, r.cfg.BatchSize)
	if err != nil {
		return 0, fmt.Errorf("outbox: claim: %w", err)
	}
	sem := make(chan struct{}, r.cfg.Concurrency)
	var wg sync.WaitGroup
	for _, e := range entries {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			r.process(ctx, e)
		})
	}
	wg.Wait()
	return len(entries), nil
}

func (r *Relay) process(ctx context.Context, entry model.OutboxEntry) {
	log := r.d.Logger.With("org_id", string(entry.OrgID), "message_id", string(entry.MessageID),
		"attempts", entry.Attempts)
	// Stop before the lease ends so no other relay can claim the entry
	// while this dispatch is still running.
	deadline := r.d.Clock.Now().Add(r.cfg.DispatchTimeout)
	if !entry.LeaseUntil.IsZero() && entry.LeaseUntil.Before(deadline) {
		deadline = entry.LeaseUntil
	}
	timeout := deadline.Sub(r.d.Clock.Now())
	if timeout <= 0 {
		log.WarnContext(ctx, "outbox lease ended before dispatch; leaving it to the next claim")
		r.record(ctx, outcomeExpired)
		return
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	err := r.d.Dispatcher.Dispatch(dctx, entry.OrgID, entry.MessageID, entry.Stream)
	cancel()
	if err == nil {
		r.record(ctx, outcomeSent)
		if aerr := r.d.Outbox.Ack(ctx, entry.OrgID, entry.MessageID); aerr != nil && !errors.Is(aerr, model.ErrNotFound) {
			log.WarnContext(ctx, "outbox ack failed", "error", aerr)
		}
		return
	}
	if permanent(err) || entry.Attempts >= r.cfg.MaxAttempts {
		log.WarnContext(ctx, "outbox dispatch abandoned", "error", err)
		if permanent(err) {
			r.record(ctx, outcomePermanent)
		} else {
			r.record(ctx, outcomeExhausted)
		}
		if gerr := r.giveUp(ctx, entry, delivery.GiveUpDetail(err, entry.Attempts)); gerr != nil {
			log.ErrorContext(ctx, "outbox give-up failed", "error", gerr)
		}
		return
	}
	log.InfoContext(ctx, "outbox dispatch failed; retrying", "error", err)
	r.record(ctx, outcomeRetry)
	rs, ok := r.d.Outbox.(Rescheduler)
	if !ok {
		return // retried when the claim lease ends; Claim keeps counting attempts
	}
	if rerr := rs.Reschedule(ctx, entry.OrgID, entry.MessageID, r.d.Clock.Now().Add(r.Backoff(entry.Attempts))); rerr != nil {
		// The lease still expires, so the entry is retried anyway.
		log.WarnContext(ctx, "outbox reschedule failed", "error", rerr)
	}
}

func (r *Relay) record(ctx context.Context, outcome string) {
	r.outcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// permanent reports whether a dispatch error can never succeed on retry: the
// message, its credential or domain is gone, or the stored content is
// unusable. Unavailable and deferred errors stay retryable.
func permanent(err error) bool {
	if errors.Is(err, model.ErrUnavailable) {
		return false
	}
	return errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrInvalid)
}

// giveUp bounces every recipient still pending with detail and
// acknowledges the entry.
func (r *Relay) giveUp(ctx context.Context, entry model.OutboxEntry, detail string) error {
	err := r.d.Transactor.InTenantTx(ctx, entry.OrgID, func(ctx context.Context, tx ports.Stores) error {
		m, err := tx.Messages.GetMessage(ctx, entry.OrgID, entry.MessageID)
		switch {
		case errors.Is(err, model.ErrNotFound): // nothing left to bounce
		case err != nil:
			return fmt.Errorf("load message: %w", err)
		default:
			events, err := delivery.AbandonedEvents(&m, r.d.IDs, r.d.Clock.Now(), detail)
			if err != nil {
				return fmt.Errorf("build events: %w", err)
			}
			if err := tx.Messages.AppendEvents(ctx, entry.OrgID, events); err != nil {
				return fmt.Errorf("append events: %w", err)
			}
		}
		if err := tx.Outbox.Ack(ctx, entry.OrgID, entry.MessageID); err != nil {
			return fmt.Errorf("ack: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("outbox: give up: %w", err)
	}
	return nil
}
