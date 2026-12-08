// Package reputation protects the platform's sending reputation
// (docs/DELIVERABILITY.md §4–§5, ADR-008, ADR-023):
//
//   - circuit breakers per organization stream and per sending-domain
//     stream, fed by the delivery results the MTA reports (Observe), with
//     warning, open, half-open and closed states;
//   - the volume anomaly detector, which holds an organization whose hourly
//     volume jumps far above its 7-day baseline (AdmitVolume);
//   - the egress IP warmup: daily caps per pool and ISP family, and the
//     daily decision to advance, hold or back off (Warmup).
//
// All state lives in the shared ports.ReputationStore (Valkey in
// production) and the egress inventory, never only in one replica's
// memory: breakers tripped by one replica pause sends on all of them, and
// concurrent transitions are serialized by the store's compare-and-swap.
// The send path reads breakers through a short per-replica cache and
// spends one store call per message for the volume; counters are updated
// off the send path, from delivery results.
//
// Every transition is audited in the organization's audit log, counted in
// concord_reputation_breaker_transitions_total (no organization label) and,
// when the breaker opens or leaves the open state, published as the
// sending.paused or sending.resumed webhook.
package reputation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Deps are the service's dependencies; Events and Meter are optional, and
// Domains is needed by Status only.
type Deps struct {
	// Store holds the shared state.
	Store ports.ReputationStore
	// Tx audits transitions (and enqueues their webhooks) per
	// organization.
	Tx ports.Transactor
	// Events publishes transitions as webhooks; nil publishes none.
	Events ports.ReputationEvents
	// Domains lists the organization's domains for Status.
	Domains DomainLister
	// IDs generates audit IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Logger receives operational logs (never addresses).
	Logger *slog.Logger
	// Meter records transitions; nil records nothing.
	Meter metric.Meter
}

// Service is the reputation use case. It is safe for concurrent use.
type Service struct {
	d        Deps
	cfg      Config
	recorder *audit.Recorder

	transitions metric.Int64Counter
	failures    metric.Int64Counter
	observed    metric.Int64Counter
	// bounceRatio and complaintRatio record the long-window rates of each
	// sending domain the breakers judge (no domain label).
	bounceRatio    metric.Float64Histogram
	complaintRatio metric.Float64Histogram

	mu        sync.Mutex
	cache     map[string]cached
	baselines map[model.OrgID]baseline
}

type cached struct {
	b  model.Breaker
	at time.Time
}

type baseline struct {
	limit int64
	at    time.Time
}

// maxCache bounds the per-replica caches; past it they start over.
const maxCache = 100_000

// New validates deps and cfg and returns the service.
func New(d Deps, cfg Config) (*Service, error) {
	if d.Store == nil || d.Tx == nil || d.IDs == nil || d.Clock == nil || d.Logger == nil {
		return nil, errors.New("reputation: store, transactor, ids, clock and logger are required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if d.Events == nil {
		d.Events = noEvents{}
	}
	meter := d.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("reputation")
	}
	s := &Service{
		d: d, cfg: cfg.WithDefaults(), recorder: audit.NewRecorder(d.IDs, d.Clock),
		cache: map[string]cached{}, baselines: map[model.OrgID]baseline{},
	}
	var err error
	if s.transitions, err = meter.Int64Counter("concord_reputation_breaker_transitions_total",
		metric.WithDescription("Circuit-breaker transitions by scope, stream, from, to and cause (no organization).")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if s.failures, err = meter.Int64Counter("concord_reputation_errors_total",
		metric.WithDescription("Reputation operations that failed, by operation (observe, audit, sweep, warmup).")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if s.observed, err = meter.Int64Counter("concord_reputation_outcomes_total",
		metric.WithDescription("Delivery outcomes counted into the reputation windows, by outcome.")); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if s.bounceRatio, err = meter.Float64Histogram("concord_domain_hard_bounce_ratio_24h",
		metric.WithDescription("Hard-bounce rate of a sending domain's stream over the long window (24 h), "+
			"recorded each time its breaker is judged with at least the minimum attempts, by stream."),
		metric.WithExplicitBucketBoundaries(0.005, 0.01, 0.02, 0.03, 0.04, 0.05, 0.075, 0.1, 0.2, 0.5)); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	if s.complaintRatio, err = meter.Float64Histogram("concord_domain_complaint_ratio_24h",
		metric.WithDescription("Complaint rate of a sending domain's stream over the long window (24 h), "+
			"recorded each time its breaker is judged with at least the minimum deliveries, by stream."),
		metric.WithExplicitBucketBoundaries(0.0001, 0.0003, 0.0005, 0.0008, 0.001, 0.002, 0.003, 0.005, 0.01, 0.05)); err != nil {
		return nil, fmt.Errorf("reputation: metrics: %w", err)
	}
	return s, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

type noEvents struct{}

func (noEvents) BreakerChanged(context.Context, ports.Stores, model.BreakerChange) error { return nil }

// Observation is the outcomes of one organization's domain stream in one
// batch of delivery results.
type Observation struct {
	// OrgID is the organization.
	OrgID model.OrgID
	// DomainID is the sending domain.
	DomainID model.DomainID
	// Stream is the message stream.
	Stream model.Stream
	// Pool is the egress pool the messages were routed to
	// (model.InventoryPool); empty skips the pool counters.
	Pool string
	// Counts are the new outcomes.
	Counts model.OutcomeCounts
}

// Observe counts delivery outcomes into the rolling windows of the
// organization stream, the domain stream and the pool, then re-evaluates
// the organization and domain breakers. It runs after the results were
// committed and off the send path; an error means some outcomes were not
// counted (they are not retried: the results are already recorded).
func (s *Service) Observe(ctx context.Context, obs []Observation) error {
	now := s.d.Clock.Now()
	var errs []error
	for _, o := range obs {
		if o.Counts.IsZero() {
			continue
		}
		s.countOutcomes(ctx, o.Counts)
		subjects := []model.ReputationSubject{model.OrgSubject(o.OrgID, o.Stream)}
		if o.DomainID != "" {
			subjects = append(subjects, model.DomainSubject(o.OrgID, o.DomainID, o.Stream))
		}
		for _, subj := range subjects {
			if err := s.d.Store.AddOutcomes(ctx, subj, now, o.Counts); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := s.Evaluate(ctx, subj, o.Counts); err != nil {
				errs = append(errs, err)
			}
		}
		if o.Pool != "" {
			if err := s.d.Store.AddOutcomes(ctx, model.PoolSubject(o.Pool), now, o.Counts); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		s.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "observe")))
		return fmt.Errorf("reputation: observe: %w", err)
	}
	return nil
}

func (s *Service) countOutcomes(ctx context.Context, c model.OutcomeCounts) {
	for name, n := range map[string]int64{
		"delivered": c.Delivered, "bounced": c.Bounced - c.HardBounced, "hard_bounced": c.HardBounced,
		"complained": c.Complained, "deferred": c.Deferred,
	} {
		if n > 0 {
			s.observed.Add(ctx, n, metric.WithAttributes(attribute.String("outcome", name)))
		}
	}
}

// maxSwapAttempts bounds the compare-and-swap retries of one transition.
const maxSwapAttempts = 5

// errContended reports a transition that lost every compare-and-swap.
var errContended = errors.New("reputation: breaker changed concurrently too often")

// Evaluate re-evaluates subj's breaker after delta new outcomes (zero for a
// sweep): it trips, warns, moves to half-open after the cool-down, closes
// or keeps the state, and records the transition.
func (s *Service) Evaluate(ctx context.Context, subj model.ReputationSubject, delta model.OutcomeCounts) error {
	_, err := s.update(ctx, subj, func(b model.Breaker, now time.Time) (model.Breaker, bool, error) {
		return s.decide(ctx, b, delta, now)
	})
	return err
}

// update applies change to subj's breaker with compare-and-swap retries
// and returns the stored breaker; change returns the next breaker and
// whether it differs. A change of state, and every operator reset, is
// recorded as a transition.
func (s *Service) update(ctx context.Context, subj model.ReputationSubject,
	change func(b model.Breaker, now time.Time) (model.Breaker, bool, error),
) (model.Breaker, error) {
	for range maxSwapAttempts {
		b, err := s.d.Store.GetBreaker(ctx, subj)
		if err != nil {
			return model.Breaker{}, fmt.Errorf("reputation: %w", err)
		}
		now := s.d.Clock.Now()
		next, changed, err := change(b, now)
		if err != nil || !changed {
			return b, err
		}
		next.Subject, next.Version = subj, b.Version
		stored, ok, err := s.d.Store.SwapBreaker(ctx, next)
		if err != nil {
			return model.Breaker{}, fmt.Errorf("reputation: %w", err)
		}
		if !ok {
			continue
		}
		s.remember(stored, now)
		if stored.State != b.State || stored.Cause == model.CauseOperator {
			s.transitioned(ctx, b.State, stored, now)
		}
		return stored, nil
	}
	return model.Breaker{}, errContended
}

// judge returns the most severe finding for c: 2 (trip), 1 (warn) or 0,
// with its cause. A rate counts only with at least minAttempts final
// outcomes (bounce) or minDelivered deliveries (complaint) and MinEvents
// events.
func (s *Service) judge(c model.OutcomeCounts, minAttempts, minDelivered int64) (int, model.BreakerCause) {
	level, cause := 0, model.CauseNone
	if c.Attempts() >= minAttempts && c.HardBounced >= s.cfg.MinEvents {
		switch r := c.BounceRate(); {
		case r > s.cfg.BounceTrip:
			level, cause = 2, model.CauseHardBounceRate
		case r >= s.cfg.BounceWarn:
			level, cause = 1, model.CauseHardBounceRate
		}
	}
	if c.Delivered >= minDelivered && c.Complained >= s.cfg.MinEvents {
		switch r := c.ComplaintRate(); {
		case r > s.cfg.ComplaintTrip:
			return 2, model.CauseComplaintRate // complaints weigh most
		case r >= s.cfg.ComplaintWarn && level < 1:
			level, cause = 1, model.CauseComplaintRate
		}
	}
	return level, cause
}

// windows judges the short and the long window of subj at now.
func (s *Service) windows(ctx context.Context, subj model.ReputationSubject, now time.Time) (int, model.BreakerCause, error) {
	short, err := s.d.Store.Counts(ctx, subj, now, s.cfg.ShortWindow)
	if err != nil {
		return 0, "", fmt.Errorf("reputation: %w", err)
	}
	long, err := s.d.Store.Counts(ctx, subj, now, s.cfg.LongWindow)
	if err != nil {
		return 0, "", fmt.Errorf("reputation: %w", err)
	}
	if subj.Scope == model.ScopeDomain {
		s.recordDomainRates(ctx, subj.Stream, long)
	}
	l1, c1 := s.judge(short, s.cfg.MinAttempts, s.cfg.MinDelivered)
	l2, c2 := s.judge(long, s.cfg.MinAttempts, s.cfg.MinDelivered)
	if l2 > l1 || (l2 == l1 && c2 == model.CauseComplaintRate) {
		return l2, c2, nil
	}
	return l1, c1, nil
}

// recordDomainRates records a sending domain's long-window rates, each only
// with the sample the breakers require (SECURITY_AND_OBSERVABILITY.md Part
// II §4: hard bounces <= 4% with at least 100 sends, complaints <= 0.08%).
// The breakers act on the rates per domain; the histograms show how many
// judgments come close to the limits without naming a tenant.
func (s *Service) recordDomainRates(ctx context.Context, stream model.Stream, long model.OutcomeCounts) {
	attrs := metric.WithAttributes(attribute.String("stream", string(stream)))
	if long.Attempts() >= s.cfg.MinAttempts {
		s.bounceRatio.Record(ctx, long.BounceRate(), attrs)
	}
	if long.Delivered >= s.cfg.MinDelivered {
		s.complaintRatio.Record(ctx, long.ComplaintRate(), attrs)
	}
}

// trip returns b opened at now for cause.
func (s *Service) trip(b model.Breaker, cause model.BreakerCause, now time.Time) model.Breaker {
	trips := b.Trips
	if b.LastTripAt.IsZero() || now.Sub(b.LastTripAt) > s.cfg.TripMemory {
		trips = 0
	}
	trips++
	cool := s.cfg.Cooldown
	for i := 1; i < trips && cool < s.cfg.MaxCooldown; i++ {
		cool *= 2
	}
	cool = min(cool, s.cfg.MaxCooldown)
	return model.Breaker{
		Subject: b.Subject, State: model.BreakerOpen, Cause: cause, Since: now, CooldownUntil: now.Add(cool),
		Trips: trips, LastTripAt: now, ReviewRequired: trips >= s.cfg.ReviewAfterTrips, ExemptUntil: b.ExemptUntil,
	}
}

// decide is the state machine of one breaker.
func (s *Service) decide(ctx context.Context, b model.Breaker, delta model.OutcomeCounts, now time.Time) (model.Breaker, bool, error) {
	switch b.State {
	case model.BreakerOpen:
		if b.Paused(now) {
			return b, false, nil // results of mail sent before the trip
		}
		next := b
		next.State, next.Since, next.Probe = model.BreakerHalfOpen, now, delta
		return next, true, nil
	case model.BreakerHalfOpen:
		next, changed := s.probe(b, delta, now)
		return next, changed, nil
	default: // closed, warning
		level, cause, err := s.windows(ctx, b.Subject, now)
		if err != nil {
			return b, false, err
		}
		switch {
		case level == 2:
			return s.trip(b, cause, now), true, nil
		case level == 1 && (b.State != model.BreakerWarning || b.Cause != cause):
			next := b
			next.State, next.Cause, next.Since = model.BreakerWarning, cause, now
			return next, true, nil
		case level == 0 && b.State == model.BreakerWarning:
			if b.Cause == model.CauseDMARCFailures && now.Before(b.CooldownUntil) {
				return b, false, nil // an external signal holds until it expires
			}
			return s.closed(b, now), true, nil
		}
		return b, false, nil
	}
}

// probe judges a half-open breaker after delta: it trips again on a bad
// probe, closes after ProbeAttempts outcomes or HalfOpenMax, and otherwise
// accumulates the probe.
func (s *Service) probe(b model.Breaker, delta model.OutcomeCounts, now time.Time) (model.Breaker, bool) {
	probe := b.Probe.Add(delta)
	if level, cause := s.judge(probe, s.cfg.ProbeMinSample, s.cfg.ProbeMinSample); level == 2 {
		return s.trip(b, cause, now), true
	}
	if probe.Attempts() >= s.cfg.ProbeAttempts || now.Sub(b.Since) >= s.cfg.HalfOpenMax {
		return s.closed(b, now), true
	}
	if delta.IsZero() {
		return b, false
	}
	next := b
	next.Probe = probe
	return next, true
}

// closed returns b closed at now; the trip history stays for the memory.
func (s *Service) closed(b model.Breaker, now time.Time) model.Breaker {
	return model.Breaker{
		Subject: b.Subject, State: model.BreakerClosed, Since: now, Trips: b.Trips, LastTripAt: b.LastTripAt,
		ExemptUntil: b.ExemptUntil,
	}
}

// remember puts b in the replica's cache.
func (s *Service) remember(b model.Breaker, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.cache) >= maxCache {
		clear(s.cache)
	}
	s.cache[b.Subject.Key()] = cached{b: b, at: now}
}

// Breaker returns subj's breaker as this replica last read it, at most
// CacheTTL old. A store failure is returned (callers fail closed).
func (s *Service) Breaker(ctx context.Context, subj model.ReputationSubject) (model.Breaker, error) {
	now := s.d.Clock.Now()
	key := subj.Key()
	s.mu.Lock()
	c, ok := s.cache[key]
	s.mu.Unlock()
	if ok && now.Sub(c.at) < s.cfg.CacheTTL && !now.Before(c.at) {
		return c.b, nil
	}
	b, err := s.d.Store.GetBreaker(ctx, subj)
	if err != nil {
		return model.Breaker{}, fmt.Errorf("reputation: %w", err)
	}
	s.remember(b, now)
	return b, nil
}

// actions are the audit action verbs per new state.
var actions = map[model.BreakerState]string{
	model.BreakerOpen: "tripped", model.BreakerHalfOpen: "half_open",
	model.BreakerClosed: "closed", model.BreakerWarning: "warning",
}

// transitioned records a transition: metric, log, audit and webhook.
func (s *Service) transitioned(ctx context.Context, from model.BreakerState, b model.Breaker, now time.Time) {
	verb := actions[b.State]
	if b.Cause == model.CauseOperator {
		verb = "reset"
	}
	s.record(ctx, from, b, now, verb)
}

func (s *Service) record(ctx context.Context, from model.BreakerState, b model.Breaker, now time.Time, verb string) {
	subj := b.Subject
	s.transitions.Add(ctx, 1, metric.WithAttributes(
		attribute.String("scope", string(subj.Scope)), attribute.String("stream", string(subj.Stream)),
		attribute.String("from", string(from)), attribute.String("to", string(b.State)),
		attribute.String("cause", string(b.Cause))))
	level := slog.LevelInfo
	if b.State == model.BreakerOpen {
		level = slog.LevelWarn
	}
	s.d.Logger.Log(ctx, level, "reputation breaker transition", "org_id", string(subj.OrgID),
		"scope", string(subj.Scope), "domain_id", string(subj.DomainID), "stream", string(subj.Stream),
		"from", string(from), "to", string(b.State), "cause", string(b.Cause), "review_required", b.ReviewRequired)
	if subj.OrgID == "" {
		return
	}
	result := audit.ResultOK
	if b.State == model.BreakerOpen {
		result = string(reason.SendingPaused)
	}
	sum := sha256.Sum256([]byte(subj.Key()))
	entry := audit.Entry{
		Action:       "circuit_breaker." + string(subj.Scope) + "." + verb,
		ArgsSHA256:   hex.EncodeToString(sum[:]),
		ResultReason: result,
	}
	err := s.d.Tx.InTenantTx(ctx, subj.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if _, err := s.recorder.RecordSystem(ctx, tx.Audit, subj.OrgID, entry); err != nil {
			return err //nolint:wrapcheck // logged below
		}
		return s.d.Events.BreakerChanged(ctx, tx, model.BreakerChange{Breaker: b, From: from, At: now})
	})
	if err != nil {
		s.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "audit")))
		s.d.Logger.ErrorContext(ctx, "auditing a reputation breaker transition failed", "org_id", string(subj.OrgID),
			"scope", string(subj.Scope), "to", string(b.State), "error", err)
	}
}

// Sweep moves the open breakers whose cool-down ended to half-open (up to
// limit) and returns how many it moved. Replicas may sweep at once: the
// compare-and-swap lets one of them make each move.
func (s *Service) Sweep(ctx context.Context, limit int) (int, error) {
	due, err := s.d.Store.DueBreakers(ctx, s.d.Clock.Now(), limit)
	if err != nil {
		return 0, fmt.Errorf("reputation: sweep: %w", err)
	}
	var errs []error
	for _, subj := range due {
		if err := s.Evaluate(ctx, subj, model.OutcomeCounts{}); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		s.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", "sweep")))
		return len(due), fmt.Errorf("reputation: sweep: %w", err)
	}
	return len(due), nil
}

// Reset closes subj's breaker on a platform operator's decision (the
// review of a tripped breaker or of a volume hold): the trip history is
// cleared and, for a volume hold, the detector is suspended for exempt (0:
// DefaultReleaseExemption). It is audited as a reset.
func (s *Service) Reset(ctx context.Context, subj model.ReputationSubject, exempt time.Duration) (model.Breaker, error) {
	if err := subj.Validate(); err != nil || subj.Scope == model.ScopePool {
		return model.Breaker{}, model.Invalid("subject", "must be an organization, domain or volume subject")
	}
	if exempt <= 0 {
		exempt = s.cfg.ReleaseExemption
	}
	return s.update(ctx, subj, func(_ model.Breaker, now time.Time) (model.Breaker, bool, error) {
		next := model.Breaker{Subject: subj, State: model.BreakerClosed, Cause: model.CauseOperator, Since: now}
		if subj.Scope == model.ScopeVolume {
			next.ExemptUntil = now.Add(exempt)
		}
		return next, true, nil
	})
}

// Warn records an external warning signal on subj until until (the DMARC
// failures of feedback reports): a closed breaker moves to warning with
// cause, and a warning of the same cause is extended. It never opens a
// breaker and leaves a breaker in any other state (a warning of a delivery
// cause, open, half-open) as it is. Delivery outcomes may still move the
// breaker on; once until has passed, the next evaluation without a
// finding closes it.
func (s *Service) Warn(ctx context.Context, subj model.ReputationSubject, cause model.BreakerCause, until time.Time) error {
	if err := subj.Validate(); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	_, err := s.update(ctx, subj, func(b model.Breaker, now time.Time) (model.Breaker, bool, error) {
		switch {
		case !until.After(now):
			return b, false, nil
		case b.State == model.BreakerClosed:
			next := b
			next.State, next.Cause, next.Since, next.CooldownUntil = model.BreakerWarning, cause, now, until
			return next, true, nil
		case b.State == model.BreakerWarning && b.Cause == cause && until.After(b.CooldownUntil):
			next := b
			next.CooldownUntil = until
			return next, true, nil
		default:
			return b, false, nil
		}
	})
	return err
}
