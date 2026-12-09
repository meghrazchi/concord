// Package retention enforces the message body retention of
// docs/COMPLIANCE.md §3: the Purger deletes the bodies whose retention has
// passed (transactional: the organization's tx_body_purge_days, 0 to 90
// days, default 30; marketing: 90 days; and at most 90 days for any body,
// even one still waiting for delivery). The message ledger (metadata,
// recipients, events) remains.
//
// Each body is deleted from the ports.BlobStore first and the message is
// marked purged afterwards (ports.RetentionStore.MarkBodyPurged). A crash
// between the two steps leaves a message that still points at a deleted
// body: the next pass lists it again, the delete finds nothing (which
// counts as done) and the mark completes. A body is therefore never left
// behind without a message pointing at it.
package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults of Config.
const (
	DefaultInterval  = 10 * time.Minute
	DefaultBatchSize = 500
)

// markTimeout bounds recording one purge.
const markTimeout = 10 * time.Second

// Config tunes the purger. Zero fields take the defaults.
type Config struct {
	// Interval is the idle wait between passes, and so the usual delay of
	// a purge past the end of a body's retention.
	Interval time.Duration
	// BatchSize bounds the bodies of one pass; at most ports.MaxPurgeBatch.
	BatchSize int
}

// WithDefaults fills zero fields with the defaults.
func (c Config) WithDefaults() Config {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	if c.BatchSize == 0 {
		c.BatchSize = DefaultBatchSize
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the
// field.
func (c Config) Validate() error {
	var errs []error
	if c.Interval < time.Second {
		errs = append(errs, model.Invalid("interval", "must be at least 1s"))
	}
	if c.BatchSize < 1 || c.BatchSize > ports.MaxPurgeBatch {
		errs = append(errs, model.Invalid("batch_size", fmt.Sprintf("must be between 1 and %d", ports.MaxPurgeBatch)))
	}
	return errors.Join(errs...)
}

// Deps are the purger's dependencies; Logger and Meter are optional.
type Deps struct {
	// Retention lists the due bodies and records their purge.
	Retention ports.RetentionStore
	// Blobs holds the bodies.
	Blobs ports.BlobStore
	// Clock decides what is due and stamps the purge.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records purge metrics (nil records nothing). No metric has an
	// organization label.
	Meter metric.Meter
}

// Result is the outcome of one pass.
type Result struct {
	// Listed is the number of due bodies the pass found.
	Listed int
	// Purged is the number of bodies deleted and marked.
	Purged int
	// Failed is the number of bodies left for the next pass.
	Failed int
}

// Purger deletes message bodies whose retention has passed. It runs in
// every Mail Core replica: replicas may list the same bodies, and both
// steps of a purge are idempotent, so a body purged twice costs one
// redundant delete. Passes follow each other at once while a backlog
// remains. The owner runs Run in one goroutine.
type Purger struct {
	retention ports.RetentionStore
	blobs     ports.BlobStore
	clock     ports.Clock
	log       *slog.Logger
	cfg       Config
	purged    metric.Int64Counter
	failures  metric.Int64Counter
	duration  metric.Float64Histogram
}

// New returns a purger.
func New(deps Deps, cfg Config) (*Purger, error) {
	if deps.Retention == nil || deps.Blobs == nil || deps.Clock == nil {
		return nil, errors.New("retention: purger: Retention, Blobs and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("retention: purger: %w", err)
	}
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("retention")
	}
	purger := &Purger{retention: deps.Retention, blobs: deps.Blobs, clock: deps.Clock, log: log, cfg: cfg}
	var err error
	if purger.purged, err = meter.Int64Counter("concord_body_purge_total",
		metric.WithDescription("Message bodies purged after their retention, by stream."),
		metric.WithUnit("{body}")); err != nil {
		return nil, fmt.Errorf("retention: metric: %w", err)
	}
	if purger.failures, err = meter.Int64Counter("concord_body_purge_failures_total",
		metric.WithDescription("Body purges that failed (a listing pass, or one body left for the next pass)."),
		metric.WithUnit("{failure}")); err != nil {
		return nil, fmt.Errorf("retention: metric: %w", err)
	}
	if purger.duration, err = meter.Float64Histogram("concord_body_purge_duration_seconds",
		metric.WithDescription("Duration of one body purge pass."), metric.WithUnit("s")); err != nil {
		return nil, fmt.Errorf("retention: metric: %w", err)
	}
	return purger, nil
}

// Config returns the effective configuration.
func (p *Purger) Config() Config { return p.cfg }

// Run purges until ctx ends, then returns nil after the pass in flight.
func (p *Purger) Run(ctx context.Context) error {
	timer := time.NewTimer(p.cfg.Interval)
	defer timer.Stop()
	for {
		r, err := p.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			p.log.WarnContext(ctx, "body purge failed", "error", err)
		}
		// A backlog remains when the batch was full and progress was made
		// (a batch that failed entirely waits, instead of spinning).
		if err == nil && r.Listed == p.cfg.BatchSize && r.Purged > 0 {
			continue
		}
		timer.Reset(p.cfg.Interval)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

// RunOnce runs one pass: it lists up to BatchSize due bodies and purges
// each. A body that fails is logged, counted and left for the next pass;
// it does not stop the others. The error reports a failed listing only.
func (p *Purger) RunOnce(ctx context.Context) (Result, error) {
	start := time.Now()
	defer func() { p.duration.Record(ctx, time.Since(start).Seconds()) }()
	now := p.clock.Now()
	candidates, err := p.retention.ListPurgeableBodies(ctx, now, p.cfg.BatchSize)
	if err != nil {
		p.failures.Add(ctx, 1)
		return Result{}, fmt.Errorf("retention: list: %w", err)
	}
	result := Result{Listed: len(candidates)}
	for i := range candidates {
		if ctx.Err() != nil {
			break
		}
		c := &candidates[i]
		if err := p.purge(ctx, c, now); err != nil {
			result.Failed++
			p.failures.Add(ctx, 1)
			p.log.WarnContext(ctx, "body purge of one message failed",
				"org_id", string(c.OrgID), "message_id", string(c.MessageID), "error", err)
			continue
		}
		result.Purged++
		p.purged.Add(ctx, 1, metric.WithAttributes(attribute.String("stream", string(c.Stream))))
	}
	return result, nil
}

// purge deletes one body, then records it. The order matters: see the
// package documentation.
func (p *Purger) purge(ctx context.Context, candidate *model.PurgeCandidate, now time.Time) error {
	if err := p.blobs.Delete(ctx, candidate.OrgID, candidate.BlobKey); err != nil && !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("retention: delete body: %w", err)
	}
	// Recording is detached from the caller's cancellation: once the body
	// is gone, the ledger should say so even during shutdown (otherwise the
	// next pass finishes it).
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	// ErrNotFound: the message was deleted meanwhile (its organization was
	// removed); there is nothing left to mark.
	if err := p.retention.MarkBodyPurged(mctx, candidate.OrgID, candidate.MessageID, candidate.BlobKey, now); err != nil &&
		!errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("retention: mark purged: %w", err)
	}
	return nil
}
