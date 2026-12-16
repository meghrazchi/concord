package domain

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Defaults for ReconcileConfig (docs/DNS.md §2, "Drift reconciler").
const (
	DefaultReconcilePollInterval   = 30 * time.Second
	DefaultReconcileLease          = 2 * time.Minute
	DefaultReconcileConcurrency    = 4
	DefaultReconcileActiveInterval = 6 * time.Hour
	DefaultReconcileRetryMin       = time.Minute
	DefaultReconcileRetryMax       = time.Hour
	DefaultReconcilePendingExpiry  = 7 * 24 * time.Hour
)

// maxReconcileConcurrency bounds ReconcileConfig.Concurrency.
const maxReconcileConcurrency = 64

// ReconcileConfig tunes the DNS reconciler. Zero fields take the defaults.
type ReconcileConfig struct {
	// PollInterval is the idle wait between claims.
	PollInterval time.Duration
	// Lease is how long a claimed domain is hidden from other replicas; it
	// must leave room for the lookups (VerifyTimeout) and the commit.
	Lease time.Duration
	// Concurrency bounds the domains checked at once (and claimed at once,
	// so every claimed domain starts well inside its lease).
	Concurrency int
	// ActiveInterval is the drift-check period of a healthy active domain.
	ActiveInterval time.Duration
	// RetryMin is the wait after the first failed check of a pending or
	// degraded domain; it doubles per consecutive failure up to RetryMax.
	RetryMin time.Duration
	// RetryMax caps the wait between failed checks.
	RetryMax time.Duration
	// PendingExpiry stops scheduled checks of pending domains this long
	// after they were added; they can still be verified on demand.
	PendingExpiry time.Duration
}

// WithDefaults fills zero fields with the defaults.
func (c ReconcileConfig) WithDefaults() ReconcileConfig {
	pick := func(v, def time.Duration) time.Duration {
		if v == 0 {
			return def
		}
		return v
	}
	c.PollInterval = pick(c.PollInterval, DefaultReconcilePollInterval)
	c.Lease = pick(c.Lease, DefaultReconcileLease)
	c.ActiveInterval = pick(c.ActiveInterval, DefaultReconcileActiveInterval)
	c.RetryMin = pick(c.RetryMin, DefaultReconcileRetryMin)
	c.RetryMax = pick(c.RetryMax, DefaultReconcileRetryMax)
	c.PendingExpiry = pick(c.PendingExpiry, DefaultReconcilePendingExpiry)
	if c.Concurrency == 0 {
		c.Concurrency = DefaultReconcileConcurrency
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the
// field.
func (c ReconcileConfig) Validate() error {
	var errs []error
	for _, setting := range []struct {
		field string
		v     time.Duration
	}{
		{"poll_interval", c.PollInterval},
		{"active_interval", c.ActiveInterval},
		{"retry_min", c.RetryMin},
		{"retry_max", c.RetryMax},
		{"pending_expiry", c.PendingExpiry},
	} {
		if setting.v <= 0 {
			errs = append(errs, model.Invalid(setting.field, "must be positive"))
		}
	}
	if c.Lease < 2*VerifyTimeout {
		errs = append(errs, model.Invalid("lease", fmt.Sprintf("must be at least %s (twice the verification timeout)", 2*VerifyTimeout)))
	}
	if c.RetryMin > c.RetryMax {
		errs = append(errs, model.Invalid("retry_min", "must not exceed retry_max"))
	}
	if c.RetryMax > c.ActiveInterval {
		errs = append(errs, model.Invalid("retry_max", "must not exceed active_interval"))
	}
	if c.Concurrency < 1 || c.Concurrency > maxReconcileConcurrency {
		errs = append(errs, model.Invalid("concurrency", fmt.Sprintf("must be between 1 and %d", maxReconcileConcurrency)))
	}
	return errors.Join(errs...)
}

// Reconciler is the DNS drift loop (ADR-016, docs/DNS.md §2). It runs in
// every Mail Core replica: each pass claims the domains that are due through
// ports.DomainStore.ClaimDomainChecks (a lease, so replicas never check the
// same domain at once), verifies them like Verify and schedules the next
// check:
//
//   - every required record verified: the domain is (or becomes) active and
//     is checked again after ActiveInterval;
//   - otherwise: retried after RetryMin, doubling per consecutive failure up
//     to RetryMax, until it is verified (pending domains stop after
//     PendingExpiry).
//
// Each pass also releases the domains that stayed unverified past
// PendingExpiry and removes lapsed claims (Release).
//
// Transitions are audited with the platform as the actor and reported to
// ports.DomainEvents, in the transaction that writes the schedule. The
// schedule write is fenced by the claim, so a replica whose lease ran out
// commits nothing. The commit locks the domain first and drops the result
// when a check whose lookups started later (a customer's Verify) committed
// in the meantime. The owner runs Run in one goroutine.
type Reconciler struct {
	svc     *Service
	domains ports.DomainStore
	cfg     ReconcileConfig
}

// NewReconciler returns the reconciler of the service's domains. The
// service needs a Resolver.
func (s *Service) NewReconciler(cfg ReconcileConfig) (*Reconciler, error) {
	if s.resolver == nil {
		return nil, fmt.Errorf("domain: reconciler: no DNS resolver configured: %w", model.ErrUnavailable)
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("domain: reconciler: %w", err)
	}
	return &Reconciler{svc: s, domains: s.domains, cfg: cfg}, nil
}

// Config returns the effective configuration.
func (r *Reconciler) Config() ReconcileConfig { return r.cfg }

// Backoff returns the wait after the failures-th consecutive failed check
// (1-based).
func (r *Reconciler) Backoff(failures int) time.Duration {
	d := r.cfg.RetryMin
	for i := 1; i < failures && d < r.cfg.RetryMax; i++ {
		d *= 2
	}
	return min(d, r.cfg.RetryMax)
}

// Run checks due domains until ctx ends, then returns nil after the batch in
// flight has finished.
func (r *Reconciler) Run(ctx context.Context) error {
	timer := time.NewTimer(r.cfg.PollInterval)
	defer timer.Stop()
	for {
		n, err := r.RunOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.svc.log.WarnContext(ctx, "dns reconciler claim failed", "error", err)
		}
		if _, err := r.Release(ctx); err != nil && ctx.Err() == nil {
			r.svc.log.WarnContext(ctx, "domain release pass failed", "error", err)
		}
		if err == nil && n == r.cfg.Concurrency {
			continue // more domains are likely due
		}
		timer.Reset(r.cfg.PollInterval)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}

// RunOnce claims one batch of due domains, checks them with bounded
// concurrency and returns the number claimed.
func (r *Reconciler) RunOnce(ctx context.Context) (int, error) {
	now := r.svc.clock.Now()
	claimed, err := r.domains.ClaimDomainChecks(ctx, now, r.cfg.Lease, now.Add(-r.cfg.PendingExpiry), r.cfg.Concurrency)
	if err != nil {
		r.failed(ctx, "claim")
		return 0, fmt.Errorf("domain: claim checks: %w", err)
	}
	var wg sync.WaitGroup
	for i := range claimed {
		wg.Go(func() { r.reconcile(ctx, claimed[i]) })
	}
	wg.Wait()
	return len(claimed), nil
}

func (r *Reconciler) failed(ctx context.Context, stage string) {
	r.svc.metrics.reconcile.Add(ctx, 1, metric.WithAttributes(attribute.String("stage", stage)))
}

// reconcile checks one claimed domain and commits the result. domain.NextCheckAt
// is the claim.
func (r *Reconciler) reconcile(ctx context.Context, domain model.Domain) {
	svc := r.svc
	log := svc.log.With("org_id", string(domain.OrgID), "domain_id", string(domain.ID))
	// Stop at the end of the lease, after which another replica may claim
	// the domain.
	ctx, cancel := context.WithTimeout(ctx, domain.NextCheckAt.Sub(svc.clock.Now()))
	defer cancel()
	loaded, keys, err := svc.loadKeys(ctx, domain.OrgID, domain.ID)
	var plan []model.DNSRecord
	if err == nil {
		plan, err = svc.planFor(ctx, loaded, keys)
	}
	if err != nil {
		if !errors.Is(err, model.ErrNotFound) { // a deleted domain needs nothing
			r.failed(ctx, "check")
			log.WarnContext(ctx, "dns reconciler could not load the domain", "error", err)
		}
		return
	}
	// Repair Concord's own _dk records before checking the customer's
	// CNAMEs through them. The customer's zone is never written here.
	if err := svc.repairDelegatedKeys(ctx, loaded, keys); err != nil {
		log.WarnContext(ctx, "dns reconciler could not repair the delegated dkim keys", "error", err)
	}
	checks, err := svc.check(ctx, loaded, plan, triggerScheduled)
	if err != nil {
		r.failed(ctx, "check")
		log.WarnContext(ctx, "dns reconciler check did not finish", "error", err)
		return
	}
	now := svc.clock.Now()
	var change *model.DomainStatusChange
	err = svc.tx.InTenantTx(ctx, domain.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		change, err = r.store(ctx, tx, domain, checks, now)
		return err
	})
	switch {
	case errors.Is(err, model.ErrConflict):
		r.failed(ctx, "claim_lost")
		log.InfoContext(ctx, "dns reconciler lost its claim; the result is discarded")
	case err != nil:
		r.failed(ctx, "commit")
		log.WarnContext(ctx, "dns reconciler could not store the check", "error", err)
	default:
		svc.committed(ctx, change, triggerScheduled)
	}
}

// store commits the result of a scheduled check of the claimed domain inside
// tx and returns the transition (nil when the status stays).
func (r *Reconciler) store(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck, now time.Time) (*model.DomainStatusChange, error) {
	svc := r.svc
	// Locks the domain first: no other check or status write commits
	// until this transaction ends.
	cur, err := current(ctx, tx, domain.OrgID, domain.ID)
	if err != nil {
		return nil, err
	}
	stored, stale, err := superseded(ctx, tx, cur, checks)
	if err != nil {
		return nil, err
	}
	if stale {
		// A verification that looked the records up after this check
		// committed first: keep its result and status, and schedule
		// from it.
		checks = stored
	}
	sched := model.DomainCheckSchedule{Claim: domain.NextCheckAt, CheckedAt: now}
	if nextStatus(cur.Status, checks) == model.DomainActive && allVerified(checks) {
		sched.NextCheckAt = now.Add(r.cfg.ActiveInterval)
	} else {
		sched.Failures = domain.CheckFailures + 1
		sched.NextCheckAt = now.Add(r.Backoff(sched.Failures))
	}
	// Fenced by the claim: when another replica took the domain over,
	// this fails with ErrConflict before anything else is written or
	// reported.
	if err := tx.Domains.ScheduleDomainCheck(ctx, domain.OrgID, domain.ID, sched); err != nil {
		return nil, fmt.Errorf("domain: schedule check: %w", err)
	}
	if stale {
		return nil, nil //nolint:nilnil // no transition: the fresher check already applied its own
	}
	if err := tx.Domains.PutDNSChecks(ctx, domain.OrgID, domain.ID, checks); err != nil {
		return nil, fmt.Errorf("domain: store checks: %w", err)
	}
	applied, change, err := svc.apply(ctx, tx, cur, checks, func(ctx context.Context, e audit.Entry) error {
		_, err := svc.audit.RecordSystem(ctx, tx.Audit, domain.OrgID, e)
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return nil, err
	}
	return change, svc.syncCertificates(ctx, tx, applied, checks)
}
