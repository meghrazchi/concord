package organization

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Purger defaults.
const (
	DefaultPurgeInterval = time.Hour
	DefaultPurgeBatch    = 10
	// bodyBatch bounds the bodies listed per round of one organization.
	bodyBatch = 500
	// purgeServiceName is the audit actor of the purge.
	purgeServiceName = "org-purge"
	markTimeout      = 10 * time.Second
)

// PurgerConfig tunes the purger. Zero fields take the defaults.
type PurgerConfig struct {
	// Interval is the idle wait between passes.
	Interval time.Duration
	// BatchSize bounds the organizations of one pass.
	BatchSize int
}

// WithDefaults fills zero fields.
func (c PurgerConfig) WithDefaults() PurgerConfig {
	if c.Interval == 0 {
		c.Interval = DefaultPurgeInterval
	}
	if c.BatchSize == 0 {
		c.BatchSize = DefaultPurgeBatch
	}
	return c
}

// Validate checks a configuration after WithDefaults.
func (c PurgerConfig) Validate() error {
	var errs []error
	if c.Interval < time.Second {
		errs = append(errs, model.Invalid("interval", "must be at least 1s"))
	}
	if c.BatchSize < 1 || c.BatchSize > ports.MaxOrganizationPurgeBatch {
		errs = append(errs, model.Invalid("batch_size", fmt.Sprintf("must be between 1 and %d", ports.MaxOrganizationPurgeBatch)))
	}
	return errors.Join(errs...)
}

// PurgerDeps are the purger's dependencies; Logger and Meter are optional.
type PurgerDeps struct {
	// Tx writes the audit event of a purge.
	Tx ports.Transactor
	// Audit records it.
	Audit *audit.Recorder
	// Organizations lists the due organizations, their bodies, and purges them.
	Organizations ports.OrganizationPurgeStore
	// Retention records each body deleted from the blob store.
	Retention ports.RetentionStore
	// Blobs holds the message bodies.
	Blobs ports.BlobStore
	// BlobErasure removes whatever else the blob store holds for the
	// organization once its bodies are deleted (a body written for a
	// message whose ledger transaction failed). Optional: the PostgreSQL
	// blob driver keeps its blobs in rows that the purge deletes.
	BlobErasure ports.BlobOrganizationEraser
	// Clock decides what is due.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records metrics (nil records nothing). No metric has an
	// organization label.
	Meter metric.Meter
}

// PurgeResult is the outcome of one pass.
type PurgeResult struct {
	// Listed is the number of due organizations.
	Listed int
	// Purged is the number removed.
	Purged int
	// Failed is the number left for the next pass.
	Failed int
}

// Purger removes the organizations whose deletion grace period has ended:
// it deletes their message bodies from the blob store, records the purge in
// the audit log (which outlives the organization), and removes every
// PostgreSQL row. Every step is idempotent, so a crash in between is
// finished by the next pass, in any replica. What the purge does not reach
// is listed in docs/COMPLIANCE.md §3.
type Purger struct {
	d        PurgerDeps
	cfg      PurgerConfig
	log      *slog.Logger
	purged   metric.Int64Counter
	failures metric.Int64Counter
}

// NewPurger returns a purger.
func NewPurger(deps PurgerDeps, cfg PurgerConfig) (*Purger, error) {
	if deps.Tx == nil || deps.Audit == nil || deps.Organizations == nil || deps.Retention == nil || deps.Blobs == nil || deps.Clock == nil {
		return nil, errors.New("organization: purger: Tx, Audit, Organizations, Retention, Blobs and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("organization: purger: %w", err)
	}
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("organization")
	}
	purger := &Purger{d: deps, cfg: cfg, log: log}
	var err error
	if purger.purged, err = meter.Int64Counter("concord_organization_purge_total",
		metric.WithDescription("Organizations purged after their deletion grace period."),
		metric.WithUnit("{organization}")); err != nil {
		return nil, fmt.Errorf("organization: metric: %w", err)
	}
	if purger.failures, err = meter.Int64Counter("concord_organization_purge_failures_total",
		metric.WithDescription("Organization purges that failed (a listing, or one organization left for the next pass)."),
		metric.WithUnit("{failure}")); err != nil {
		return nil, fmt.Errorf("organization: metric: %w", err)
	}
	return purger, nil
}

// Config returns the effective configuration.
func (p *Purger) Config() PurgerConfig { return p.cfg }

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
			p.log.WarnContext(ctx, "organization purge failed", "error", err)
		}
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

// RunOnce purges up to BatchSize due organizations. One that fails is
// logged, counted and left for the next pass; the error reports a failed
// listing only.
func (p *Purger) RunOnce(ctx context.Context) (PurgeResult, error) {
	cutoff := p.d.Clock.Now().Add(-model.DeletionGracePeriod)
	due, listErr := p.d.Organizations.ListPurgeableOrganizations(ctx, cutoff, p.cfg.BatchSize)
	if listErr != nil {
		p.failures.Add(ctx, 1)
		return PurgeResult{}, fmt.Errorf("organization: list purgeable: %w", listErr)
	}
	result := PurgeResult{Listed: len(due)}
	for _, org := range due {
		if ctx.Err() != nil {
			break
		}
		p.tally(ctx, org, cutoff, &result)
	}
	return result, nil //nolint:nilerr // a canceled pass is a shutdown, not a failure.
}

// tally purges one organization and counts the outcome in result.
func (p *Purger) tally(ctx context.Context, org model.OrgID, cutoff time.Time, result *PurgeResult) {
	removed, err := p.purge(ctx, org, cutoff)
	switch {
	case err != nil:
		result.Failed++
		p.failures.Add(ctx, 1)
		p.log.WarnContext(ctx, "organization purge failed", "org_id", string(org), "error", err)
	case removed:
		result.Purged++
		p.purged.Add(ctx, 1)
	}
}

// purge removes one organization. The order matters: bodies first (they are
// found through rows that the last step deletes), then everything else the
// blob store holds under the organization, the audit event before the
// organization row it needs, the rows last. What other services keep about
// the organization is removed after the rows, from the record the rows' own
// deletion leaves (ports.OrganizationPurgeStore.ListPurgedOrganizations).
func (p *Purger) purge(ctx context.Context, org model.OrgID, cutoff time.Time) (bool, error) {
	if err := p.deleteBodies(ctx, org); err != nil {
		return false, err
	}
	if err := p.eraseRemainingBlobs(ctx, org); err != nil {
		return false, err
	}
	err := p.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		_, err := p.d.Audit.RecordService(ctx, tx.Audit, org, purgeServiceName, audit.Entry{
			Action: ActionPurgeStarted, ResultReason: audit.ResultOK,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if errors.Is(err, model.ErrNotFound) {
		return false, nil // purged meanwhile by another replica.
	}
	if err != nil {
		return false, fmt.Errorf("organization: purge audit: %w", err)
	}
	removed, err := p.d.Organizations.PurgeOrganization(ctx, org, cutoff)
	if err != nil {
		return false, fmt.Errorf("organization: purge rows: %w", err)
	}
	return removed, nil
}

// eraseRemainingBlobs removes the objects left under the organization's
// blob prefix once its bodies are gone.
func (p *Purger) eraseRemainingBlobs(ctx context.Context, org model.OrgID) error {
	if p.d.BlobErasure == nil {
		return nil
	}
	removed, err := p.d.BlobErasure.DeleteOrganization(ctx, org)
	if err != nil {
		return fmt.Errorf("organization: erase blobs: %w", err)
	}
	if removed > 0 {
		p.log.InfoContext(ctx, "organization purge removed blobs no message pointed at", "org_id", string(org), "blobs", removed)
	}
	return nil
}

// deleteBodies deletes the organization's bodies from the blob store and
// marks them purged until none is left. A round that makes no progress
// fails the organization for this pass.
func (p *Purger) deleteBodies(ctx context.Context, org model.OrgID) error {
	for {
		bodies, err := p.d.Organizations.ListBodies(ctx, org, bodyBatch)
		if err != nil {
			return fmt.Errorf("organization: list bodies: %w", err)
		}
		if len(bodies) == 0 {
			return nil
		}
		done := 0
		var firstErr error
		for i := range bodies {
			if ctx.Err() != nil {
				return ctx.Err() //nolint:wrapcheck // the caller stops.
			}
			if err := p.deleteBody(ctx, &bodies[i]); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			done++
		}
		if done == 0 {
			return firstErr
		}
	}
}

func (p *Purger) deleteBody(ctx context.Context, body *model.PurgeCandidate) error {
	if err := p.d.Blobs.Delete(ctx, body.OrgID, body.BlobKey); err != nil && !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("organization: delete body: %w", err)
	}
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	err := p.d.Retention.MarkBodyPurged(mctx, body.OrgID, body.MessageID, body.BlobKey, p.d.Clock.Now())
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("organization: mark purged: %w", err)
	}
	return nil
}
