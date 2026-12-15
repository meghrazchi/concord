package contact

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

// Defaults of RunnerConfig.
const (
	DefaultRunnerInterval = 5 * time.Second
	DefaultJobsPerPass    = 4
	DefaultJobLease       = 10 * time.Minute
	// ImportBatchSize is how many rows one transaction upserts.
	ImportBatchSize = 500
	// MaxImportAttempts is how many times a job is claimed before it is
	// given up: a job whose runner keeps dying must not loop forever.
	MaxImportAttempts = 3
)

// RunnerConfig tunes the import runner; zero fields take the defaults.
type RunnerConfig struct {
	// Interval is the idle wait between passes.
	Interval time.Duration
	// JobsPerPass bounds the jobs one pass claims.
	JobsPerPass int
	// Lease is how long a claimed job belongs to its runner; a longer
	// import is picked up again by another replica (and restarted).
	Lease time.Duration
}

// WithDefaults fills zero fields with the defaults.
func (c RunnerConfig) WithDefaults() RunnerConfig {
	if c.Interval == 0 {
		c.Interval = DefaultRunnerInterval
	}
	if c.JobsPerPass == 0 {
		c.JobsPerPass = DefaultJobsPerPass
	}
	if c.Lease == 0 {
		c.Lease = DefaultJobLease
	}
	return c
}

// RunnerDeps are the runner's dependencies; Logger and Meter are optional.
type RunnerDeps struct {
	// Contacts claims jobs across organizations (a platform worker).
	Contacts ports.ContactStore
	// Tx runs the tenant writes of a batch.
	Tx ports.Transactor
	// Blobs holds the uploaded files.
	Blobs ports.BlobStore
	// IDs generates contact IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives failures (never addresses).
	Logger *slog.Logger
	// Meter records job and row counters (no organization labels).
	Meter metric.Meter
}

// Runner reads the queued import files and upserts their rows. Every
// replica runs one; a job is leased to one at a time, and a runner whose
// lease was lost changes nothing (the progress write is fenced by the
// attempt count). Reprocessing a file is idempotent: upserts are by
// address. The owner runs Run in one goroutine.
type Runner struct {
	d    RunnerDeps
	cfg  RunnerConfig
	jobs metric.Int64Counter
	rows metric.Int64Counter
}

// NewRunner returns the import runner.
func NewRunner(deps RunnerDeps, cfg RunnerConfig) (*Runner, error) {
	if deps.Contacts == nil || deps.Tx == nil || deps.Blobs == nil || deps.IDs == nil || deps.Clock == nil {
		return nil, errors.New("contact: runner: Contacts, Tx, Blobs, IDs and Clock are required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Meter == nil {
		deps.Meter = noop.NewMeterProvider().Meter("contact")
	}
	cfg = cfg.WithDefaults()
	if cfg.Interval < time.Second || cfg.JobsPerPass < 1 || cfg.Lease < time.Minute {
		return nil, model.Invalid("contact_import_runner", "interval must be at least 1s, jobs at least 1 and lease at least 1m")
	}
	jobs, err := deps.Meter.Int64Counter("concord_contact_import_jobs_total",
		metric.WithDescription("Contact import jobs finished, by outcome (succeeded, failed)."))
	if err != nil {
		return nil, fmt.Errorf("contact: runner metrics: %w", err)
	}
	rows, err := deps.Meter.Int64Counter("concord_contact_import_rows_total",
		metric.WithDescription("Contact import rows by outcome (created, updated, duplicate, invalid, suppressed)."))
	if err != nil {
		return nil, fmt.Errorf("contact: runner metrics: %w", err)
	}
	return &Runner{d: deps, cfg: cfg, jobs: jobs, rows: rows}, nil
}

// Run processes jobs until ctx ends, then returns nil after the pass in
// flight.
func (r *Runner) Run(ctx context.Context) error {
	timer := time.NewTimer(r.cfg.Interval)
	defer timer.Stop()
	for {
		claimed, err := r.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.d.Logger.WarnContext(ctx, "contact import pass failed", "error", err)
		}
		if err == nil && claimed == r.cfg.JobsPerPass {
			continue
		}
		timer.Reset(r.cfg.Interval)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

// RunOnce claims up to JobsPerPass due jobs and processes each; it returns
// how many it claimed. A job that fails is recorded as failed and does not
// stop the others. The error reports a failed claim only.
func (r *Runner) RunOnce(ctx context.Context) (int, error) {
	claimed, err := r.d.Contacts.ClaimImportJobs(ctx, r.d.Clock.Now(), r.cfg.Lease, r.cfg.JobsPerPass)
	if err != nil {
		return 0, fmt.Errorf("contact: claim import jobs: %w", err)
	}
	for i := range claimed {
		r.process(ctx, &claimed[i]) // a canceled ctx leaves the job to its lease
	}
	return len(claimed), nil
}

// process runs one claimed job to its outcome.
func (r *Runner) process(ctx context.Context, job *model.ImportJob) {
	job.StartedAt = r.d.Clock.Now()
	job.TotalRows, job.Created, job.Updated, job.Duplicates, job.Invalid, job.Suppressed = 0, 0, 0, 0, 0, 0
	job.Errors = nil
	failure := model.ImportFailureAbandoned
	if job.Attempts <= MaxImportAttempts {
		failure = r.importFile(ctx, job)
	}
	if ctx.Err() != nil {
		return // shutting down: the lease runs out and another replica retries
	}
	// Recording the outcome and removing the file are detached from the
	// caller's cancellation: a finished file should not be read twice.
	detached, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	job.FinishedAt = r.d.Clock.Now()
	job.Status, job.FailureCode = model.ImportSucceeded, failure
	outcome := "succeeded"
	if failure != "" {
		job.Status = model.ImportFailed
		outcome = "failed"
	}
	if err := r.save(detached, job); err != nil {
		r.d.Logger.WarnContext(ctx, "contact import result not saved", "job_id", string(job.ID), "error", err)
		return
	}
	if err := r.d.Blobs.Delete(detached, job.OrgID, job.BlobKey); err != nil && !errors.Is(err, model.ErrNotFound) {
		r.d.Logger.WarnContext(ctx, "contact import file not deleted", "job_id", string(job.ID), "error", err)
	}
	r.jobs.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	r.rows.Add(ctx, int64(job.Duplicates), metric.WithAttributes(attribute.String("outcome", "duplicate")))
	r.rows.Add(ctx, int64(job.Invalid), metric.WithAttributes(attribute.String("outcome", "invalid")))
}

func (r *Runner) save(ctx context.Context, job *model.ImportJob) error {
	err := r.d.Tx.InTenantTx(ctx, job.OrgID, func(ctx context.Context, tx ports.Stores) error {
		return tx.Contacts.SaveImportJob(ctx, job.OrgID, *job)
	})
	if err != nil {
		return fmt.Errorf("contact: save import job: %w", err)
	}
	return nil
}

// importFile streams the file into batches and returns the failure code of
// the whole file, or "" when every row was handled.
func (r *Runner) importFile(ctx context.Context, job *model.ImportJob) string {
	file, err := r.d.Blobs.Get(ctx, job.OrgID, job.BlobKey)
	if err != nil {
		r.d.Logger.WarnContext(ctx, "contact import file unreadable", "job_id", string(job.ID), "error", err)
		return model.ImportFailureUnreadable
	}
	defer func() {
		if err := file.Close(); err != nil {
			r.d.Logger.WarnContext(ctx, "contact import file close failed", "job_id", string(job.ID), "error", err)
		}
	}()
	batch := newImportBatch(job)
	_, err = ReadCSV(file, r.d.Clock.Now(), func(row Row) error {
		if !batch.add(row) {
			return nil
		}
		if len(batch.rows) < ImportBatchSize {
			return nil
		}
		return r.flush(ctx, job, batch)
	})
	if err == nil {
		err = r.flush(ctx, job, batch)
	}
	switch {
	case err == nil:
		return ""
	case FailureCode(err) != "":
		return FailureCode(err)
	default:
		r.d.Logger.WarnContext(ctx, "contact import stopped", "job_id", string(job.ID), "error", err)
		return model.ImportFailureUnreadable
	}
}

// importBatch collects the valid, distinct rows of one transaction.
type importBatch struct {
	job  *model.ImportJob
	rows []Row
	seen map[string]struct{}
}

func newImportBatch(job *model.ImportJob) *importBatch {
	return &importBatch{job: job, seen: make(map[string]struct{})}
}

// add counts the row and keeps it when it is valid and not a repeat; it
// reports whether the row was kept.
func (b *importBatch) add(row Row) bool {
	b.job.TotalRows++
	if row.Problem != nil {
		b.job.Invalid++
		b.note(*row.Problem)
		return false
	}
	if _, repeated := b.seen[row.Email]; repeated {
		b.job.Duplicates++
		b.note(model.ImportRowError{Row: row.Line, Field: columnEmail, Code: model.ImportRowDuplicate})
		return false
	}
	b.seen[row.Email] = struct{}{}
	b.rows = append(b.rows, row)
	return true
}

func (b *importBatch) note(problem model.ImportRowError) {
	if len(b.job.Errors) < model.MaxImportRowErrors {
		b.job.Errors = append(b.job.Errors, problem)
	}
}

// upserts turns rows into upserts. A suppressed address takes the status its
// suppression implies; it never becomes subscribed.
func (r *Runner) upserts(rows []Row, blocked map[string]model.Suppression, provenance model.Provenance, now time.Time) ([]model.ContactUpsert, error) {
	upserts := make([]model.ContactUpsert, len(rows))
	for i := range rows {
		contactUUID, err := r.d.IDs.NewUUID()
		if err != nil {
			return nil, fmt.Errorf("contact id: %w", err)
		}
		var suppression *model.Suppression
		if entry, found := blocked[rows[i].Email]; found {
			suppression = &entry
		}
		status := statusFor(provenance, "", suppression)
		var confirmed time.Time
		if status == model.ContactSubscribed {
			confirmed = now
		}
		upserts[i] = model.ContactUpsert{
			ID: model.NewContactID(contactUUID), Email: rows[i].Email, Attributes: rows[i].Attributes,
			Timezone: rows[i].Timezone, Status: status, Consent: rows[i].Consent, DoubleOptInAt: confirmed, At: now,
		}
	}
	return upserts, nil
}

// flush upserts the collected rows in one tenant transaction, then saves
// the progress. A suppressed address is stored with the status its
// suppression implies; it never becomes subscribed.
func (r *Runner) flush(ctx context.Context, job *model.ImportJob, batch *importBatch) error {
	if len(batch.rows) == 0 {
		return nil
	}
	rows := batch.rows
	batch.rows = nil
	now := r.d.Clock.Now()
	emails := make([]string, len(rows))
	for i := range rows {
		emails[i] = rows[i].Email
	}
	var created, updated, suppressed int
	err := r.d.Tx.InTenantTx(ctx, job.OrgID, func(ctx context.Context, tx ports.Stores) error {
		blocked, err := tx.Suppressions.FindSuppressions(ctx, job.OrgID, emails, model.StreamMarketing)
		if err != nil {
			return fmt.Errorf("suppressions: %w", err)
		}
		upserts, err := r.upserts(rows, blocked, job.Provenance, now)
		if err != nil {
			return err
		}
		suppressed = len(blocked)
		results, err := tx.Contacts.UpsertContacts(ctx, job.OrgID, upserts)
		if err != nil {
			return fmt.Errorf("upsert: %w", err)
		}
		for i := range results {
			if results[i].Created {
				created++
			}
		}
		updated = len(results) - created
		return nil
	})
	if err != nil {
		return fmt.Errorf("contact: import batch: %w", err)
	}
	job.Created += created
	job.Updated += updated
	job.Suppressed += suppressed
	r.rows.Add(ctx, int64(created), metric.WithAttributes(attribute.String("outcome", "created")))
	r.rows.Add(ctx, int64(updated), metric.WithAttributes(attribute.String("outcome", "updated")))
	r.rows.Add(ctx, int64(suppressed), metric.WithAttributes(attribute.String("outcome", "suppressed")))
	job.LeaseUntil = now.Add(r.cfg.Lease)
	return r.save(ctx, job)
}
