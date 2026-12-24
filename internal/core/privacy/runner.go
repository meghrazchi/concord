package privacy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

const (
	runnerInterval = 5 * time.Second
	jobLease       = 10 * time.Minute
	jobsPerPass    = 4
	maxAttempts    = 3
	runnerName     = "privacy-export"
)

// RunnerDeps are the runner's dependencies. Identity, Logger and Meter are
// optional: without a console there are no members or accounts to export.
type RunnerDeps struct {
	Tx       ports.Transactor
	Exports  ports.PrivacyStore
	Identity ports.IdentityStore
	Blobs    ports.BlobStore
	Clock    ports.Clock
	Audit    *audit.Recorder
	// Logger receives failures (IDs only).
	Logger *slog.Logger
	// Meter counts finished jobs (no organization labels).
	Meter metric.Meter
}

// Runner builds pending exports and deletes expired archives. Every replica
// runs one; a job is leased to one at a time and a runner that lost its
// lease writes nothing.
type Runner struct {
	d    RunnerDeps
	jobs metric.Int64Counter
}

// NewRunner returns the runner.
func NewRunner(deps RunnerDeps) (*Runner, error) {
	if deps.Tx == nil || deps.Exports == nil || deps.Blobs == nil || deps.Clock == nil || deps.Audit == nil {
		return nil, errors.New("privacy: runner: Tx, Exports, Blobs, Clock and Audit are required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Meter == nil {
		deps.Meter = noop.NewMeterProvider().Meter("privacy")
	}
	jobs, err := deps.Meter.Int64Counter("concord_privacy_export_jobs_total",
		metric.WithDescription("Finished data export jobs by outcome."), metric.WithUnit("{job}"))
	if err != nil {
		return nil, fmt.Errorf("privacy: metric: %w", err)
	}
	return &Runner{d: deps, jobs: jobs}, nil
}

// Run works until ctx ends, then returns nil.
func (r *Runner) Run(ctx context.Context) error {
	ticker := time.NewTicker(runnerInterval)
	defer ticker.Stop()
	for {
		if _, err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			r.d.Logger.WarnContext(ctx, "privacy export pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// RunOnce claims and works the due jobs and returns how many it claimed. A
// job that fails is left for another attempt once its lease passes.
func (r *Runner) RunOnce(ctx context.Context) (int, error) {
	now := r.d.Clock.Now()
	due, err := r.d.Exports.ClaimPrivacyExports(ctx, now, now.Add(jobLease), jobsPerPass)
	if err != nil {
		return 0, fmt.Errorf("privacy: claim: %w", err)
	}
	for i := range due {
		if err := r.work(ctx, due[i]); err != nil && ctx.Err() == nil {
			r.d.Logger.WarnContext(ctx, "privacy export failed", "org_id", string(due[i].OrgID), "export_id", string(due[i].ID), "error", err)
		}
	}
	return len(due), nil
}

func (r *Runner) work(ctx context.Context, job model.PrivacyExport) error {
	if job.Status == model.ExportCompleted {
		return r.expire(ctx, job)
	}
	if job.Attempts > maxAttempts {
		return r.fail(ctx, job, model.ExportFailureInternal)
	}
	archive, err := r.build(ctx, job)
	if errors.Is(err, errTooLarge) {
		return r.fail(ctx, job, model.ExportFailureTooLarge)
	}
	if err != nil {
		return err
	}
	// The key is per attempt, so a retry after a crash never meets its own
	// half-finished object.
	key := fmt.Sprintf("exports/%s-%d.zip", job.ID, job.Attempts)
	size, err := r.d.Blobs.Put(ctx, job.OrgID, key, bytes.NewReader(archive), model.MaxExportBytes)
	if err != nil {
		return fmt.Errorf("store archive: %w", err)
	}
	now := r.d.Clock.Now()
	job.Status, job.BlobKey, job.SizeBytes = model.ExportCompleted, key, size
	job.CompletedAt, job.ExpiresAt, job.LeaseUntil = now, now.Add(model.ExportLifetime), now
	written, err := r.finish(ctx, job, ActionExportDone)
	if err != nil || !written {
		return errors.Join(err, r.remove(ctx, job.OrgID, key))
	}
	return nil
}

func (r *Runner) expire(ctx context.Context, job model.PrivacyExport) error {
	if err := r.remove(ctx, job.OrgID, job.BlobKey); err != nil {
		return err
	}
	job.Status, job.BlobKey, job.LeaseUntil = model.ExportExpired, "", r.d.Clock.Now()
	_, err := r.finish(ctx, job, ActionExportExpired)
	return err
}

func (r *Runner) fail(ctx context.Context, job model.PrivacyExport, code string) error {
	now := r.d.Clock.Now()
	job.Status, job.FailureCode, job.CompletedAt, job.LeaseUntil = model.ExportFailed, code, now, now
	_, err := r.finish(ctx, job, ActionExportFailed)
	return err
}

func (r *Runner) remove(ctx context.Context, org model.OrgID, key string) error {
	if key == "" {
		return nil
	}
	if err := r.d.Blobs.Delete(ctx, org, key); err != nil && !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("delete archive: %w", err)
	}
	return nil
}

// finish writes the job's outcome and its audit event in one transaction.
func (r *Runner) finish(ctx context.Context, job model.PrivacyExport, action string) (bool, error) {
	var written bool
	err := r.d.Tx.InTenantTx(ctx, job.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if written, err = tx.Privacy.FinishPrivacyExport(ctx, job.OrgID, job); err != nil || !written {
			return err //nolint:wrapcheck // wrapped below.
		}
		_, err = r.d.Audit.RecordService(ctx, tx.Audit, job.OrgID, runnerName, audit.Entry{Action: action})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return false, fmt.Errorf("finish export: %w", err)
	}
	if written {
		r.jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", string(job.Status))))
	}
	return written, nil
}
