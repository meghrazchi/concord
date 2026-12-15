// Package billingexport reports the usage record to the billing provider
// (ADR-027 and its 2026-12-15 addendum). Once per interval it finds the
// closed UTC days whose recipients accepted (usage_daily.accepted) differ
// from what the export ledger says was reported, reports the difference
// through billing.Provider and records it in the ledger.
//
// Exactly once in effect: a report carries an idempotency key made of the
// organization, the day, the metric and the revision, and the ledger's
// primary key admits each revision once. A crash between the provider call
// and the ledger write repeats the call with the same key, which the
// provider ignores. A later correction of a day (the aggregator is late) is
// the next revision with the difference only, never a changed record.
//
// The exporter holds no tenant data beyond what it reports: an opaque
// organization ID, a day and a count. It runs in every Mail Core replica;
// replicas that report the same revision at the same time are harmless for
// the reasons above.
package billingexport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults of Config.
const (
	DefaultInterval     = time.Hour
	DefaultGrace        = time.Hour
	DefaultLookbackDays = 35
	DefaultBatchSize    = 200
	// maxConsecutiveFailures ends a pass early: a provider that fails this
	// many reports in a row is down, and every further attempt only adds
	// load. The next pass resumes where the ledger says.
	maxConsecutiveFailures = 5
)

// Config tunes the exporter. Zero fields take the defaults.
type Config struct {
	// Interval is the wait between passes.
	Interval time.Duration
	// Grace is how long after midnight UTC a day stays open for late
	// metering before it is exported.
	Grace time.Duration
	// LookbackDays is how many closed days a pass looks at: the window in
	// which a late correction is still exported. At least a billing month.
	LookbackDays int
	// BatchSize is the balances read per page.
	BatchSize int
}

// WithDefaults fills zero fields.
func (c Config) WithDefaults() Config {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	if c.Grace == 0 {
		c.Grace = DefaultGrace
	}
	if c.LookbackDays == 0 {
		c.LookbackDays = DefaultLookbackDays
	}
	if c.BatchSize == 0 {
		c.BatchSize = DefaultBatchSize
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the field.
func (c Config) Validate() error {
	var errs []error
	if c.Interval < time.Minute {
		errs = append(errs, model.Invalid("interval", "must be at least 1m"))
	}
	if c.Grace < 0 || c.Grace > 12*time.Hour {
		errs = append(errs, model.Invalid("grace", "must be between 0 and 12h"))
	}
	if c.LookbackDays < 1 || c.LookbackDays > model.MaxUsageDays {
		errs = append(errs, model.Invalid("lookback_days", fmt.Sprintf("must be between 1 and %d", model.MaxUsageDays)))
	}
	if c.BatchSize < 1 || c.BatchSize > model.MaxBillingBalancePage {
		errs = append(errs, model.Invalid("batch_size", fmt.Sprintf("must be between 1 and %d", model.MaxBillingBalancePage)))
	}
	return errors.Join(errs...)
}

// Deps are the exporter's dependencies; Logger and Meter are optional.
type Deps struct {
	// Billing is the export ledger and the customer references.
	Billing ports.BillingStore
	// Organizations names the customer at the provider.
	Organizations ports.OrganizationStore
	// Provider receives the reports.
	Provider billing.Provider
	// Clock tells which days are closed.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing). No metric has an
	// organization label.
	Meter metric.Meter
}

// Result is the outcome of one pass.
type Result struct {
	// Reported is the records reported and recorded.
	Reported int
	// Quantity is their total quantity.
	Quantity int64
	// Failed is the records the provider or the ledger refused.
	Failed int
	// Overexported is the days where the ledger holds more than the usage
	// record; they are never "fixed" automatically.
	Overexported int
}

// Exporter exports usage.
type Exporter struct {
	deps      Deps
	cfg       Config
	log       *slog.Logger
	records   metric.Int64Counter
	passes    metric.Int64Counter
	lastGood  atomic.Int64
	driftPPM  atomic.Int64
	openUnits atomic.Int64
}

// New returns an exporter.
func New(deps Deps, cfg Config) (*Exporter, error) {
	if deps.Billing == nil || deps.Organizations == nil || deps.Provider == nil || deps.Clock == nil {
		return nil, errors.New("billingexport: Billing, Organizations, Provider and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("billingexport: %w", err)
	}
	exporter := &Exporter{deps: deps, cfg: cfg, log: deps.Logger}
	if exporter.log == nil {
		exporter.log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("billingexport")
	}
	if err := exporter.registerMetrics(meter); err != nil {
		return nil, err
	}
	return exporter, nil
}

func (e *Exporter) registerMetrics(meter metric.Meter) error {
	var err error
	if e.records, err = meter.Int64Counter("concord_billing_export_records_total",
		metric.WithDescription("Usage records the billing exporter handled, by result (reported, failed, overexported)."),
		metric.WithUnit("{record}")); err != nil {
		return fmt.Errorf("billingexport: metric: %w", err)
	}
	if e.passes, err = meter.Int64Counter("concord_billing_export_passes_total",
		metric.WithDescription("Billing export passes, by result (ok, error)."), metric.WithUnit("{pass}")); err != nil {
		return fmt.Errorf("billingexport: metric: %w", err)
	}
	if _, err = meter.Int64ObservableGauge("concord_billing_export_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last billing export pass that ended without a failure; 0 before the first."),
		metric.WithUnit("s"), metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(e.lastGood.Load())
			return nil
		})); err != nil {
		return fmt.Errorf("billingexport: metric: %w", err)
	}
	if _, err = meter.Int64ObservableGauge("concord_billing_reconciliation_drift_ppm",
		metric.WithDescription("Parts per million by which the export ledger differs from usage_daily over the lookback window, at the last reconciliation."),
		metric.WithUnit("{ppm}"), metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(e.driftPPM.Load())
			return nil
		})); err != nil {
		return fmt.Errorf("billingexport: metric: %w", err)
	}
	if _, err = meter.Int64ObservableGauge("concord_billing_unexported_recipients",
		metric.WithDescription("Recipients of closed days not yet in the export ledger, at the last reconciliation."),
		metric.WithUnit("{recipient}"), metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(e.openUnits.Load())
			return nil
		})); err != nil {
		return fmt.Errorf("billingexport: metric: %w", err)
	}
	return nil
}

// Config returns the effective configuration.
func (e *Exporter) Config() Config { return e.cfg }

// Run exports until ctx ends, then returns nil after the pass in flight.
func (e *Exporter) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		result, err := e.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			e.log.WarnContext(ctx, "billing export failed", "error", err, "reported", result.Reported, "failed", result.Failed)
		}
		if _, recErr := e.Reconcile(ctx); recErr != nil {
			e.log.WarnContext(ctx, "billing reconciliation failed", "error", recErr)
		}
		timer.Reset(e.cfg.Interval)
	}
}

// window is the closed days a pass looks at: the day before the one
// still open (open until Grace after midnight) back LookbackDays days.
func (e *Exporter) window() (from, to time.Time) {
	to = model.UTCDay(e.deps.Clock.Now().Add(-e.cfg.Grace)).AddDate(0, 0, -1)
	return to.AddDate(0, 0, -(e.cfg.LookbackDays - 1)), to
}

// RunOnce runs one export pass. It reports what it could and returns an
// error when records failed; the ledger keeps what succeeded, so the next
// pass resumes there.
func (e *Exporter) RunOnce(ctx context.Context) (Result, error) {
	from, to := e.window()
	filter := model.BillingBalanceFilter{From: from, To: to, OnlyOpen: true, Limit: e.cfg.BatchSize}
	var result Result
	refs := map[model.OrgID]string{}
	consecutive := 0
	for {
		page, err := e.deps.Billing.ListBillingBalances(ctx, filter)
		if err != nil {
			e.passes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
			return result, fmt.Errorf("billingexport: list balances: %w", err)
		}
		for i := range page {
			balance := page[i]
			switch open := balance.Open(); {
			case open < 0:
				result.Overexported++
				e.records.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "overexported")))
				e.log.WarnContext(ctx, "billing ledger holds more than the usage record", "day", balance.Day.Format(time.DateOnly))
			case e.exportBalance(ctx, balance, refs, &result) != nil:
				consecutive++
				if consecutive >= maxConsecutiveFailures {
					return e.finish(ctx, result, errors.New("billingexport: the provider failed repeatedly; the pass stopped"))
				}
			default:
				consecutive = 0
			}
		}
		if len(page) < filter.Limit {
			break
		}
		last := page[len(page)-1]
		filter.AfterOrg, filter.AfterDay = last.OrgID, last.Day
	}
	return e.finish(ctx, result, nil)
}

func (e *Exporter) finish(ctx context.Context, result Result, stopped error) (Result, error) {
	if stopped == nil && result.Failed > 0 {
		stopped = fmt.Errorf("billingexport: %d records failed", result.Failed)
	}
	if stopped != nil {
		e.passes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return result, stopped
	}
	e.passes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "ok")))
	e.lastGood.Store(e.deps.Clock.Now().Unix())
	return result, nil
}

// exportBalance reports and records the open quantity of one day.
func (e *Exporter) exportBalance(ctx context.Context, balance model.BillingBalance, refs map[model.OrgID]string, result *Result) error {
	fail := func(stage string, err error) error {
		result.Failed++
		e.records.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "failed")))
		e.log.WarnContext(ctx, "billing export record failed", "stage", stage, "day", balance.Day.Format(time.DateOnly), "error", err)
		return err
	}
	ref, err := e.customerRef(ctx, balance.OrgID, refs)
	if err != nil {
		return fail("customer", err)
	}
	revision := balance.Revisions + 1
	quantity := balance.Open()
	key := fmt.Sprintf("%s:%s:%s:r%d", balance.OrgID, balance.Day.Format(time.DateOnly), model.BillingMetricRecipientsAccepted, revision)
	if err := e.deps.Provider.ReportUsage(ctx, billing.UsageRecord{
		IdempotencyKey: key, CustomerRef: ref, Day: balance.Day, Metric: billing.MetricRecipientsAccepted,
		Quantity: quantity, Revision: revision,
	}); err != nil {
		return fail("report", err)
	}
	if _, err := e.deps.Billing.RecordBillingExport(ctx, balance.OrgID, model.BillingExport{
		Day: balance.Day, Metric: model.BillingMetricRecipientsAccepted, Revision: revision, Quantity: quantity,
		IdempotencyKey: key, Provider: e.deps.Provider.Name(), ExportedAt: e.deps.Clock.Now(),
	}); err != nil {
		return fail("ledger", err)
	}
	result.Reported++
	result.Quantity += quantity
	e.records.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "reported")))
	return nil
}

// customerRef returns the provider's reference of an organization, syncing
// the customer on first use. refs caches within a pass.
func (e *Exporter) customerRef(ctx context.Context, orgID model.OrgID, refs map[model.OrgID]string) (string, error) {
	if ref, ok := refs[orgID]; ok {
		return ref, nil
	}
	ref, err := e.deps.Billing.GetBillingCustomer(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		org, orgErr := e.deps.Organizations.GetOrganization(ctx, orgID)
		if orgErr != nil {
			return "", fmt.Errorf("get organization: %w", orgErr)
		}
		if ref, err = e.deps.Provider.SyncCustomer(ctx, billing.Customer{OrgID: string(orgID), DisplayName: org.Name}); err != nil {
			return "", fmt.Errorf("sync customer: %w", err)
		}
		err = e.deps.Billing.SetBillingCustomer(ctx, orgID, ref, e.deps.Provider.Name(), e.deps.Clock.Now())
	}
	if err != nil {
		return "", fmt.Errorf("customer: %w", err)
	}
	refs[orgID] = ref
	return ref, nil
}
