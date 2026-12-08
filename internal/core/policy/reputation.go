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
	DailyCap(ctx context.Context, pool string) (cap int, limited bool, err error)
}

// holdRetry is the retry interval suggested while review is pending.
const holdRetry = time.Hour

// pausedError is the SENDING_PAUSED refusal of breaker b at now.
func pausedError(b model.Breaker, now time.Time, what string) error {
	wait := b.CooldownUntil.Sub(now)
	msg := what + " is paused by a reputation circuit breaker (" + string(b.Cause) + ")"
	if b.ReviewRequired {
		wait = holdRetry
		msg += " and held for review; check deliverability health and contact support"
	} else {
		msg += "; retry after " + retryAfter(wait) + " seconds and check deliverability health"
	}
	return &model.RejectionError{
		Reason: reason.SendingPaused, Message: msg,
		Metadata: map[string]string{
			"retry_after": retryAfter(wait), "breaker_scope": string(b.Subject.Scope), "breaker_cause": string(b.Cause),
		},
	}
}

// subjectLabel names a subject in a refusal.
func subjectLabel(e *Evaluation, s model.ReputationSubject) string {
	switch s.Scope {
	case model.ScopeDomain:
		return "sending on the " + string(s.Stream) + " stream of " + e.Domain.Name
	case model.ScopeVolume:
		return "sending for this organization"
	default:
		return "sending on this organization's " + string(s.Stream) + " stream"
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
func (g BreakerGate) Check(ctx context.Context, e *Evaluation) error {
	org, stream := e.Organization.ID, e.Input.Stream
	for _, subj := range []model.ReputationSubject{
		model.VolumeSubject(org), model.OrgSubject(org, stream), model.DomainSubject(org, e.Domain.ID, stream),
	} {
		b, err := g.Reputation.Breaker(ctx, subj)
		if err != nil {
			return unavailable("reputation breaker", err)
		}
		switch {
		case b.Paused(e.Now):
			return pausedError(b, e.Now, subjectLabel(e, subj))
		case b.Throttled(e.Now):
			e.throttled = append(e.throttled, subj)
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
func (g BreakerProbeGate) Check(ctx context.Context, e *Evaluation) error {
	for _, subj := range e.throttled {
		err := consume(ctx, g.Limiter, "org:"+string(e.Organization.ID)+":breaker:"+subj.Key()+":hour",
			ports.RateLimit{Limit: g.HourlyLimit, Window: time.Hour}, len(e.Accepted()), reason.SendingPaused,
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
func (g AnomalyGate) Check(ctx context.Context, e *Evaluation) error {
	ok, err := g.Reputation.AdmitVolume(ctx, e.Organization.ID, len(e.Accepted()))
	if err != nil {
		return unavailable("volume anomaly detector", err)
	}
	if ok {
		return nil
	}
	return pausedError(model.Breaker{
		Subject: model.VolumeSubject(e.Organization.ID), State: model.BreakerOpen,
		Cause: model.CauseVolumeSpike, ReviewRequired: true,
	}, e.Now, "sending for this organization")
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
func (g WarmupGate) Check(ctx context.Context, e *Evaluation) error {
	pool := model.InventoryPool(e.Organization.ID, e.Organization.TrustTier, e.Input.Stream)
	limit, limited, err := g.Warmup.DailyCap(ctx, pool)
	if err != nil {
		return unavailable("egress warmup", err)
	}
	if !limited {
		return nil
	}
	day := model.Day(e.Now)
	untilTomorrow := day.Add(24 * time.Hour).Sub(e.Now)
	if limit <= 0 {
		return &model.RejectionError{
			Reason:   reason.RateLimited,
			Message:  "no egress IP of this sending pool may send right now; retry after " + retryAfter(holdRetry) + " seconds",
			Metadata: map[string]string{"retry_after": retryAfter(holdRetry)},
		}
	}
	counts := map[model.ISPFamily]int{}
	for _, r := range e.Accepted() {
		counts[model.ISPFamilyOf(r)]++
	}
	date := day.Format(time.DateOnly)
	for _, fam := range model.ISPFamilies() {
		n := counts[fam]
		if n == 0 {
			continue
		}
		key := "warmup:" + pool + ":" + string(fam) + ":" + date
		d, err := consumeWarmup(ctx, g.Limiter, key, limit, n)
		if err != nil {
			return err
		}
		if !d.Allowed {
			wait := min(d.RetryAfter, untilTomorrow)
			return &model.RejectionError{
				Reason: reason.RateLimited,
				Message: "today's warmup cap of this sending pool for " + string(fam) + " recipients (" +
					strconv.Itoa(limit) + ") is reached; retry after " + retryAfter(wait) + " seconds",
				Metadata: map[string]string{"retry_after": retryAfter(wait)},
			}
		}
	}
	return nil
}

// consumeWarmup takes n units of a warmup key; a message larger than the
// cap waits for a day with a larger one.
func consumeWarmup(ctx context.Context, l ports.RateLimiter, key string, limit, n int) (ports.RateDecision, error) {
	if n > limit {
		return ports.RateDecision{RetryAfter: 24 * time.Hour}, nil
	}
	d, err := l.Allow(ctx, key, ports.RateLimit{Limit: limit, Window: 24 * time.Hour}, n)
	if err != nil {
		return ports.RateDecision{}, unavailable("rate limiter", err)
	}
	return d, nil
}
