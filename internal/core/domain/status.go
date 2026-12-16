package domain

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ActionStatusPrefix starts the audit action of a status transition; the new
// status follows it ("domain.status.active", "domain.status.degraded_dns").
const ActionStatusPrefix = "domain.status."

// Triggers of a check (metric attribute values).
const (
	triggerManual    = "manual"
	triggerScheduled = "scheduled"
)

// Check outcomes (concord_domain_dns_checks_total{outcome}).
const (
	outcomeVerified   = "verified"   // every required record verified
	outcomeFailing    = "failing"    // a required record is missing or wrong
	outcomeUnresolved = "unresolved" // only temporary lookup errors
)

// metrics are the domain use case's instruments. Attributes are bounded
// enumerations (trigger, outcome, purpose, status); domain names and IDs are
// never attributes (cardinality, privacy).
type metrics struct {
	checks      metric.Int64Counter
	failures    metric.Int64Counter
	transitions metric.Int64Counter
	duration    metric.Float64Histogram
	reconcile   metric.Int64Counter
	// DKIM rotation (rotation.go).
	rotations        metric.Int64Counter
	rotationFailures metric.Int64Counter
	rotationDuration metric.Float64Histogram
	// Delegated DKIM (delegation.go).
	delegatedPublishes metric.Int64Counter
	delegatedFailures  metric.Int64Counter
	// Claims, releases, ownership loss and disputes (claims.go, release.go).
	claimEvents metric.Int64Counter
}

func newMetrics(meter metric.Meter) (*metrics, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("domain")
	}
	var instruments metrics
	var errs [11]error
	instruments.checks, errs[0] = meter.Int64Counter("concord_domain_dns_checks_total",
		metric.WithDescription("Domain DNS verifications, by trigger (manual, scheduled) and outcome (verified, failing, unresolved)."))
	instruments.failures, errs[1] = meter.Int64Counter("concord_domain_dns_record_failures_total",
		metric.WithDescription("Required DNS records found not verified, by purpose and check status."))
	instruments.transitions, errs[2] = meter.Int64Counter("concord_domain_status_transitions_total",
		metric.WithDescription("Domain status transitions, by from, to and trigger."))
	instruments.duration, errs[3] = meter.Float64Histogram("concord_domain_dns_check_duration_seconds",
		metric.WithDescription("Duration of the DNS lookups of one domain verification, by trigger."), metric.WithUnit("s"))
	instruments.reconcile, errs[4] = meter.Int64Counter("concord_domain_reconcile_errors_total",
		metric.WithDescription("DNS reconciler errors, by stage (claim, check, commit, claim_lost, release, expire)."))
	instruments.rotations, errs[5] = meter.Int64Counter("concord_dkim_rotations_total",
		metric.WithDescription("DKIM rotation steps completed, by step (started, switched, retired)."))
	instruments.rotationFailures, errs[6] = meter.Int64Counter("concord_dkim_rotation_failures_total",
		metric.WithDescription("DKIM rotation steps that failed, by step (list, load, started, publish, check, switched, retired)."))
	instruments.rotationDuration, errs[7] = meter.Float64Histogram("concord_dkim_rotation_duration_seconds",
		metric.WithDescription("Duration of one DKIM rotation pass."), metric.WithUnit("s"))
	instruments.delegatedPublishes, errs[8] = meter.Int64Counter("concord_dkim_delegated_publishes_total",
		metric.WithDescription("Publishes of delegated DKIM keys to the platform _dk zone, by source (rotation, drift, switch)."))
	instruments.delegatedFailures, errs[9] = meter.Int64Counter("concord_dkim_delegated_publish_failures_total",
		metric.WithDescription("Failed publishes of delegated DKIM keys to the platform _dk zone, by source (rotation, drift, switch)."))
	instruments.claimEvents, errs[10] = meter.Int64Counter("concord_domain_claim_events_total",
		metric.WithDescription("Domain claim rule events, by event (released, claim_started, claim_expired, taken_over, transferred, ownership_paused, dispute_opened, dispute_transferred, dispute_rejected, release_skipped, takeover_refused)."))
	for _, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("domain: metrics: %w", err)
		}
	}
	return &instruments, nil
}

// Events of concord_domain_claim_events_total.
const (
	eventReleased        = "released"
	eventClaimStarted    = "claim_started"
	eventClaimExpired    = "claim_expired"
	eventTakenOver       = "taken_over"
	eventTransferred     = "transferred"
	eventOwnershipPaused = "ownership_paused"
	eventDisputeOpened   = "dispute_opened"
	eventDisputeTransfer = "dispute_transferred"
	eventDisputeRejected = "dispute_rejected"
	eventReleaseSkipped  = "release_skipped"
	eventTakeoverRefused = "takeover_refused"
)

// claimEvent counts one event of the claim rules.
func (s *Service) claimEvent(ctx context.Context, event string) {
	s.metrics.claimEvents.Add(ctx, 1, metric.WithAttributes(attribute.String("event", event)))
}

// check verifies every record of plan (bounded by VerifyTimeout) and
// records the outcome. It fails only when ctx ends.
func (s *Service) check(ctx context.Context, domain model.Domain, plan []model.DNSRecord, trigger string) ([]model.DNSCheck, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, VerifyTimeout)
	defer cancel()
	start := s.clock.Now()
	checks := newChecker(s.resolver, s.cfg, start).checkAll(lookupCtx, plan)
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("domain: verify: %w", err)
	}
	s.inheritOwnership(ctx, domain, checks)
	s.metrics.duration.Record(ctx, s.clock.Now().Sub(start).Seconds(),
		metric.WithAttributes(attribute.String("trigger", trigger)))
	outcome := outcomeVerified
	for i := range checks {
		c := &checks[i]
		if !c.Record.Required || c.Status == model.DNSCheckVerified {
			continue
		}
		s.metrics.failures.Add(ctx, 1, metric.WithAttributes(
			attribute.String("purpose", string(c.Record.Purpose)), attribute.String("status", string(c.Status))))
		if c.Status == model.DNSCheckMissing || c.Status == model.DNSCheckMismatch {
			outcome = outcomeFailing
		} else if outcome == outcomeVerified {
			outcome = outcomeUnresolved
		}
	}
	s.metrics.checks.Add(ctx, 1, metric.WithAttributes(
		attribute.String("trigger", trigger), attribute.String("outcome", outcome)))
	return checks, nil
}

// allVerified reports whether every required record verified.
func allVerified(checks []model.DNSCheck) bool {
	for i := range checks {
		if checks[i].Record.Required && checks[i].Status != model.DNSCheckVerified {
			return false
		}
	}
	return true
}

// current reads and locks the domain inside tx (ports.DomainStore.
// LockDomain), so a transition is decided on the latest committed status
// and no other check or status write can commit until tx ends. The DNS
// answers a caller holds may still be older than a check another
// transaction committed while they were looked up: callers drop them when
// superseded says so.
func current(ctx context.Context, tx ports.Stores, orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	d, err := tx.Domains.LockDomain(ctx, orgID, id)
	if err != nil {
		return model.Domain{}, fmt.Errorf("domain: get: %w", err)
	}
	return d, nil
}

// superseded reports whether the stored checks of the domain (read after
// current locked it) come from lookups that started after the lookups of
// checks: a concurrent verification or scheduled check committed a fresher
// result, which a stale one must not overwrite. It returns the stored
// checks.
func superseded(ctx context.Context, tx ports.Stores, d model.Domain, checks []model.DNSCheck) ([]model.DNSCheck, bool, error) {
	stored, err := tx.Domains.ListDNSChecks(ctx, d.OrgID, d.ID)
	if err != nil {
		return nil, false, fmt.Errorf("domain: stored checks: %w", err)
	}
	return stored, checkedAt(stored).After(checkedAt(checks)), nil
}

// checkedAt is the start of the lookups behind checks (the latest
// CheckedAt; zero when there are none).
func checkedAt(checks []model.DNSCheck) time.Time {
	var t time.Time
	for i := range checks {
		if checks[i].CheckedAt.After(t) {
			t = checks[i].CheckedAt
		}
	}
	return t
}

// apply moves d (read inside tx) to the status the checks call for. A
// transition is audited through record and reported to the DomainEvents
// hook; the change is returned (nil when the status stays).
func (s *Service) apply(ctx context.Context, tx ports.Stores, domain model.Domain, checks []model.DNSCheck,
	record func(context.Context, audit.Entry) error,
) (model.Domain, *model.DomainStatusChange, error) {
	prev := domain.Status
	next := nextStatus(prev, checks)
	now := s.clock.Now()
	domain, lost, err := s.trackOwnership(ctx, tx, domain, next, checks, now)
	if err != nil {
		return model.Domain{}, nil, err
	}
	switch {
	case lost:
		next = model.DomainPaused
		domain, err = tx.Domains.PauseDomain(ctx, domain.OrgID, domain.ID, model.PausedOwnershipLost)
	case next == prev:
		return domain, nil, nil
	default:
		domain, err = tx.Domains.UpdateDomainStatus(ctx, domain.OrgID, domain.ID, next, now)
	}
	if err != nil {
		return model.Domain{}, nil, fmt.Errorf("domain: set status: %w", err)
	}
	if err := record(ctx, audit.Entry{Action: ActionStatusPrefix + string(next)}); err != nil {
		return model.Domain{}, nil, err
	}
	change := model.DomainStatusChange{Domain: domain, From: prev, At: now}
	if err := s.events.DomainStatusChanged(ctx, tx, change); err != nil {
		return model.Domain{}, nil, fmt.Errorf("domain: status event: %w", err)
	}
	return domain, &change, nil
}

// committed records and logs a transition once its transaction committed.
func (s *Service) committed(ctx context.Context, change *model.DomainStatusChange, trigger string) {
	if change == nil {
		return
	}
	s.metrics.transitions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("from", string(change.From)), attribute.String("to", string(change.Domain.Status)),
		attribute.String("trigger", trigger)))
	if change.Domain.PausedReason == model.PausedOwnershipLost {
		s.claimEvent(ctx, eventOwnershipPaused)
	}
	s.log.InfoContext(ctx, "domain status changed", "org_id", string(change.Domain.OrgID),
		"domain_id", string(change.Domain.ID), "from", string(change.From), "to", string(change.Domain.Status),
		"trigger", trigger)
}
