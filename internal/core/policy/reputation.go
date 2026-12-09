package policy

import (
	"context"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// ReputationReader is what the reputation gates need (reputation.Service).
type ReputationReader interface {
	// Breaker returns a subject's circuit breaker (closed when none), from
	// a short per-replica cache of the shared state. An error fails closed.
	Breaker(ctx context.Context, subj model.ReputationSubject) (model.Breaker, error)
	// AdmitVolume counts n recipients into the organization's hourly
	// volume unless that would pass its anomaly limit (false, and the
	// organization is held for review). An error fails closed.
	AdmitVolume(ctx context.Context, org model.OrgID, n int) (bool, error)
}

// WarmupCaps reports the egress warmup caps (reputation.Warmup).
type WarmupCaps interface {
	// DailyCap returns today's cap per ISP family of an inventory pool;
	// limited is false for a pool without warmup limits.
	DailyCap(ctx context.Context, pool string) (dailyCap int, limited bool, err error)
}

// holdRetry is the retry interval suggested while review is pending.
const holdRetry = time.Hour

// pausedError is the SENDING_PAUSED refusal of breaker b at now.
func pausedError(breaker model.Breaker, now time.Time, what string) error {
	wait := breaker.CooldownUntil.Sub(now)
	msg := what + " is paused by a reputation circuit breaker (" + string(breaker.Cause) + ")"
	if breaker.ReviewRequired {
		wait = holdRetry
		msg += " and held for review; check deliverability health and contact support"
	} else {
		msg += "; retry after " + retryAfter(wait) + " seconds and check deliverability health"
	}
	return &model.RejectionError{
		Reason: reason.SendingPaused, Message: msg,
		Metadata: map[string]string{
			"retry_after": retryAfter(wait), "breaker_scope": string(breaker.Subject.Scope), "breaker_cause": string(breaker.Cause),
		},
	}
}

// subjectLabel names a subject in a refusal.
func subjectLabel(evaluation *Evaluation, subject model.ReputationSubject) string {
	switch subject.Scope {
	case model.ScopeDomain:
		return "sending on the " + string(subject.Stream) + " stream of " + evaluation.Domain.Name
	case model.ScopeVolume:
		return "sending for this organization"
	default:
		return "sending on this organization's " + string(subject.Stream) + " stream"
	}
}

// BreakerGate refuses a message while a reputation circuit breaker that
// covers it is open (docs/DELIVERABILITY.md §2 gate 7): the
// organization's stream, the sending domain's stream, or the organization's
// volume hold. A breaker in half-open (or open past its cool-down) lets
// the message through to BreakerProbeGate. It spends nothing.
type BreakerGate struct {
	// Reputation reads the breakers.
	Reputation ReputationReader
}

// Name implements Gate.
func (BreakerGate) Name() string { return "breaker" }

// Check implements Gate.
func (g BreakerGate) Check(ctx context.Context, evaluation *Evaluation) error {
	org, stream := evaluation.Organization.ID, evaluation.Input.Stream
	for _, subject := range []model.ReputationSubject{
		model.VolumeSubject(org), model.OrgSubject(org, stream), model.DomainSubject(org, evaluation.Domain.ID, stream),
	} {
		breaker, err := g.Reputation.Breaker(ctx, subject)
		if err != nil {
			return unavailable("reputation breaker", err)
		}
		switch {
		case breaker.Paused(evaluation.Now):
			return pausedError(breaker, evaluation.Now, subjectLabel(evaluation, subject))
		case breaker.Throttled(evaluation.Now):
			evaluation.throttled = append(evaluation.throttled, subject)
		}
	}
	return nil
}

// BreakerProbeGate limits a message whose breaker is half-open to the
// reduced hourly rate (HalfOpenHourlyLimit recipients per subject), so a
// recovering sender proves itself on a small volume first.
type BreakerProbeGate struct {
	// Limiter counts units.
	Limiter ports.RateLimiter
	// HourlyLimit is the recipients per hour of a half-open subject.
	HourlyLimit int
}

// Name implements Gate.
func (BreakerProbeGate) Name() string { return "breaker_probe" }

// Check implements Gate.
func (g BreakerProbeGate) Check(ctx context.Context, evaluation *Evaluation) error {
	for _, subject := range evaluation.throttled {
		err := consume(ctx, g.Limiter, "org:"+string(evaluation.Organization.ID)+":breaker:"+subject.Key()+":hour",
			ports.RateLimit{Limit: g.HourlyLimit, Window: time.Hour}, len(evaluation.Accepted()), reason.SendingPaused,
			"reduced sending rate after a circuit breaker")
		if err != nil {
			return err
		}
	}
	return nil
}

// AnomalyGate counts the message's recipients into the organization's
// hourly volume and refuses it when that volume would jump past the
// anomaly limit (docs/DELIVERABILITY.md §5); the organization is then held
// for review.
type AnomalyGate struct {
	// Reputation counts the volume.
	Reputation ReputationReader
}

// Name implements Gate.
func (AnomalyGate) Name() string { return "anomaly" }

// Check implements Gate.
func (g AnomalyGate) Check(ctx context.Context, evaluation *Evaluation) error {
	isAdmitted, err := g.Reputation.AdmitVolume(ctx, evaluation.Organization.ID, len(evaluation.Accepted()))
	if err != nil {
		return unavailable("volume anomaly detector", err)
	}
	if isAdmitted {
		return nil
	}
	return pausedError(model.Breaker{
		Subject: model.VolumeSubject(evaluation.Organization.ID), State: model.BreakerOpen,
		Cause: model.CauseVolumeSpike, ReviewRequired: true,
	}, evaluation.Now, "sending for this organization")
}

// WarmupGate applies the egress warmup caps (docs/DELIVERABILITY.md §2
// gate 6, §4.2): while every IP of the message's pool is warming, the
// pool may carry only the day's cap per ISP family, counted across
// replicas in the rate limiter. Beyond it the message is refused as
// RATE_LIMITED until the next UTC day, so the sender retries (an SMTP
// 451): mail waits rather than reaching a cold IP.
type WarmupGate struct {
	// Warmup reports the caps.
	Warmup WarmupCaps
	// Limiter counts units.
	Limiter ports.RateLimiter
}

// Name implements Gate.
func (WarmupGate) Name() string { return "warmup" }

// Check implements Gate.
func (g WarmupGate) Check(ctx context.Context, evaluation *Evaluation) error {
	pool := model.InventoryPool(evaluation.Organization.ID, evaluation.Organization.TrustTier, evaluation.Input.Stream)
	dailyCap, limited, err := g.Warmup.DailyCap(ctx, pool)
	if err != nil {
		return unavailable("egress warmup", err)
	}
	if !limited {
		return nil
	}
	day := model.Day(evaluation.Now)
	untilTomorrow := day.Add(24 * time.Hour).Sub(evaluation.Now)
	if dailyCap <= 0 {
		return &model.RejectionError{
			Reason:   reason.RateLimited,
			Message:  "no egress IP of this sending pool may send right now; retry after " + retryAfter(holdRetry) + " seconds",
			Metadata: map[string]string{"retry_after": retryAfter(holdRetry)},
		}
	}
	counts := map[model.ISPFamily]int{}
	for _, recipient := range evaluation.Accepted() {
		counts[model.ISPFamilyOf(recipient)]++
	}
	date := day.Format(time.DateOnly)
	for _, family := range model.ISPFamilies() {
		n := counts[family]
		if n == 0 {
			continue
		}
		key := "warmup:" + pool + ":" + string(family) + ":" + date
		decision, err := consumeWarmup(ctx, g.Limiter, key, dailyCap, n)
		if err != nil {
			return err
		}
		if !decision.Allowed {
			wait := min(decision.RetryAfter, untilTomorrow)
			return &model.RejectionError{
				Reason: reason.RateLimited,
				Message: "today's warmup cap of this sending pool for " + string(family) + " recipients (" +
					strconv.Itoa(dailyCap) + ") is reached; retry after " + retryAfter(wait) + " seconds",
				Metadata: map[string]string{"retry_after": retryAfter(wait)},
			}
		}
	}
	return nil
}

// consumeWarmup takes n units of a warmup key; a message larger than the
// cap waits for a day with a larger one.
func consumeWarmup(ctx context.Context, limiter ports.RateLimiter, key string, limit, n int) (ports.RateDecision, error) {
	if n > limit {
		return ports.RateDecision{RetryAfter: 24 * time.Hour}, nil
	}
	decision, err := limiter.Allow(ctx, key, ports.RateLimit{Limit: limit, Window: 24 * time.Hour}, n)
	if err != nil {
		return ports.RateDecision{}, unavailable("rate limiter", err)
	}
	return decision, nil
}
