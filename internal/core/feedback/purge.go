package feedback

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Purge defaults.
const (
	// DefaultPurgeInterval is the idle wait between purge passes.
	DefaultPurgeInterval = time.Hour
	// DefaultPurgeBatch bounds the reports of one pass.
	DefaultPurgeBatch = 1000
)

// Purger deletes the reports older than model.ReportRetention (13
// months, docs/COMPLIANCE.md §3). Every Mail Core replica runs it: a purge
// is idempotent, so two replicas purging at once cost a redundant scan.
type Purger struct {
	store    ports.FeedbackStore
	clock    ports.Clock
	log      *slog.Logger
	interval time.Duration
	batch    int
}

// NewPurger returns the purger; zero interval and batch take the defaults.
func NewPurger(store ports.FeedbackStore, clk ports.Clock, log *slog.Logger, interval time.Duration, batch int) (*Purger, error) {
	if store == nil || clk == nil {
		return nil, fmt.Errorf("feedback: purger: a store and a clock are required: %w", model.ErrInvalid)
	}
	if interval == 0 {
		interval = DefaultPurgeInterval
	}
	if batch == 0 {
		batch = DefaultPurgeBatch
	}
	if interval < time.Second || batch < 1 || batch > ports.MaxFeedbackPurgeBatch {
		return nil, model.Invalid("feedback purge", "interval must be at least 1s and batch 1-10000")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Purger{store: store, clock: clk, log: log, interval: interval, batch: batch}, nil
}

// Cutoff is the first day kept at now.
func Cutoff(now time.Time) time.Time { return model.Day(now.Add(-model.ReportRetention)) }

// RunOnce purges until no full batch remains and returns the number of
// reports deleted.
func (p *Purger) RunOnce(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := p.store.PurgeFeedbackReports(ctx, Cutoff(p.clock.Now()), p.batch)
		total += n
		if err != nil {
			return total, fmt.Errorf("feedback: purge: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return total, fmt.Errorf("feedback: purge: %w", err)
		}
		if n < p.batch {
			return total, nil
		}
	}
}

// Run purges every interval until ctx ends.
func (p *Purger) Run(ctx context.Context) error {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		n, err := p.RunOnce(ctx)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			p.log.WarnContext(ctx, "feedback report purge failed", "error", err)
		case n > 0:
			p.log.InfoContext(ctx, "feedback reports purged", "reports", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
