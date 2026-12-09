package model

import (
	"strings"
	"time"
)

// Sending reputation (docs/DELIVERABILITY.md §4–§5, ADR-008, ADR-023):
// rolling delivery outcomes, circuit breakers per organization and sending
// domain, the volume anomaly hold and the egress pools.

// ReputationScope is what a reputation subject covers.
type ReputationScope string

// Reputation scopes.
const (
	// ScopeOrganization is one organization's stream.
	ScopeOrganization ReputationScope = "organization"
	// ScopeDomain is one sending domain's stream.
	ScopeDomain ReputationScope = "domain"
	// ScopeVolume is one organization's send volume (the anomaly hold).
	ScopeVolume ReputationScope = "volume"
	// ScopePool is one egress pool (platform-wide, no organization).
	ScopePool ReputationScope = "pool"
)

// ReputationSubject identifies a set of reputation counters and the
// breaker over them.
type ReputationSubject struct {
	// Scope is what the subject covers.
	Scope ReputationScope
	// OrgID is the organization (every scope but ScopePool).
	OrgID OrgID
	// DomainID is the sending domain (ScopeDomain only).
	DomainID DomainID
	// Stream is the stream (ScopeOrganization and ScopeDomain).
	Stream Stream
	// Pool is the egress pool (ScopePool only).
	Pool string
}

// OrgSubject is the subject of an organization's stream.
func OrgSubject(org OrgID, s Stream) ReputationSubject {
	return ReputationSubject{Scope: ScopeOrganization, OrgID: org, Stream: s}
}

// DomainSubject is the subject of a sending domain's stream.
func DomainSubject(org OrgID, d DomainID, s Stream) ReputationSubject {
	return ReputationSubject{Scope: ScopeDomain, OrgID: org, DomainID: d, Stream: s}
}

// VolumeSubject is the subject of an organization's volume anomaly hold.
func VolumeSubject(org OrgID) ReputationSubject {
	return ReputationSubject{Scope: ScopeVolume, OrgID: org}
}

// PoolSubject is the subject of an egress pool.
func PoolSubject(pool string) ReputationSubject {
	return ReputationSubject{Scope: ScopePool, Pool: pool}
}

// validKeyPart reports whether s may appear in a subject key: non-empty,
// at most 128 bytes of [A-Za-z0-9_-].
func validKeyPart(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// Validate checks that the subject is complete for its scope.
func (s ReputationSubject) Validate() error {
	if s.wellFormed() {
		return nil
	}
	return Invalid("subject", "is incomplete or malformed for its scope")
}

// wellFormed reports whether exactly the fields of s's scope are set.
func (s ReputationSubject) wellFormed() bool {
	orgStream := validKeyPart(string(s.OrgID)) && s.Stream.Valid() && s.Pool == ""
	switch s.Scope {
	case ScopeOrganization:
		return orgStream && s.DomainID == ""
	case ScopeDomain:
		return orgStream && validKeyPart(string(s.DomainID))
	case ScopeVolume:
		return validKeyPart(string(s.OrgID)) && s.DomainID == "" && s.Stream == StreamAll && s.Pool == ""
	case ScopePool:
		return validKeyPart(s.Pool) && s.OrgID == "" && s.DomainID == "" && s.Stream == StreamAll
	}
	return false
}

// Key is the subject's stable storage key ("org:<org>:<stream>",
// "dom:<org>:<domain>:<stream>", "vol:<org>" or "pool:<pool>").
// ParseReputationSubject reverses it.
func (s ReputationSubject) Key() string {
	switch s.Scope {
	case ScopeOrganization:
		return "org:" + string(s.OrgID) + ":" + string(s.Stream)
	case ScopeDomain:
		return "dom:" + string(s.OrgID) + ":" + string(s.DomainID) + ":" + string(s.Stream)
	case ScopeVolume:
		return "vol:" + string(s.OrgID)
	default:
		return "pool:" + s.Pool
	}
}

// ParseReputationSubject parses a Key. Errors: ErrInvalid.
func ParseReputationSubject(key string) (ReputationSubject, error) {
	parts := strings.Split(key, ":")
	var subject ReputationSubject
	switch {
	case len(parts) == 3 && parts[0] == "org":
		subject = OrgSubject(OrgID(parts[1]), Stream(parts[2]))
	case len(parts) == 4 && parts[0] == "dom":
		subject = DomainSubject(OrgID(parts[1]), DomainID(parts[2]), Stream(parts[3]))
	case len(parts) == 2 && parts[0] == "vol":
		subject = VolumeSubject(OrgID(parts[1]))
	case len(parts) == 2 && parts[0] == "pool":
		subject = PoolSubject(parts[1])
	default:
		return ReputationSubject{}, Invalid("subject", "is not a reputation subject key")
	}
	if err := subject.Validate(); err != nil {
		return ReputationSubject{}, err
	}
	return subject, nil
}

// OutcomeCounts are delivery outcomes reported by the MTA.
type OutcomeCounts struct {
	// Delivered counts acceptances by the receiving server.
	Delivered int64
	// Bounced counts permanent failures of every class (and expirations).
	Bounced int64
	// HardBounced counts the hard bounces among Bounced (bad mailbox or
	// domain), the numerator of the bounce rate.
	HardBounced int64
	// Complained counts feedback-loop complaints.
	Complained int64
	// Deferred counts temporary failures (the MTA retries).
	Deferred int64
}

// Add returns c + o.
func (c OutcomeCounts) Add(o OutcomeCounts) OutcomeCounts {
	return OutcomeCounts{
		Delivered: c.Delivered + o.Delivered, Bounced: c.Bounced + o.Bounced,
		HardBounced: c.HardBounced + o.HardBounced, Complained: c.Complained + o.Complained,
		Deferred: c.Deferred + o.Deferred,
	}
}

// IsZero reports whether every counter is zero.
func (c OutcomeCounts) IsZero() bool { return c == OutcomeCounts{} }

// Valid reports whether no counter is negative and HardBounced is part of
// Bounced.
func (c OutcomeCounts) Valid() bool {
	return c.Delivered >= 0 && c.Bounced >= 0 && c.HardBounced >= 0 && c.Complained >= 0 && c.Deferred >= 0 &&
		c.HardBounced <= c.Bounced
}

// Attempts is the number of final outcomes (delivered or bounced), the
// denominator of the bounce rate.
func (c OutcomeCounts) Attempts() int64 { return c.Delivered + c.Bounced }

// BounceRate is HardBounced / Attempts (0 without attempts).
func (c OutcomeCounts) BounceRate() float64 { return ratio(c.HardBounced, c.Attempts()) }

// ComplaintRate is Complained / Delivered (0 without deliveries), the
// mailbox providers' spam rate.
func (c OutcomeCounts) ComplaintRate() float64 { return ratio(c.Complained, c.Delivered) }

// DeferralRate is Deferred / (Attempts + Deferred) (0 without traffic).
func (c OutcomeCounts) DeferralRate() float64 { return ratio(c.Deferred, c.Attempts()+c.Deferred) }

func ratio(n, d int64) float64 {
	if d <= 0 {
		return 0
	}
	return float64(n) / float64(d)
}

// BreakerState is the state of a reputation circuit breaker.
type BreakerState string

// Breaker states. A missing breaker is closed.
const (
	// BreakerClosed: sending is allowed.
	BreakerClosed BreakerState = "closed"
	// BreakerWarning: a rate passed its warning threshold; sending is
	// allowed.
	BreakerWarning BreakerState = "warning"
	// BreakerOpen: sending is paused until the cool-down ends (or a
	// platform operator resets it when review is required).
	BreakerOpen BreakerState = "open"
	// BreakerHalfOpen: sending resumes at a reduced rate while the probe
	// outcomes are watched.
	BreakerHalfOpen BreakerState = "half_open"
)

// Valid reports whether s is a known state.
func (s BreakerState) Valid() bool {
	switch s {
	case BreakerClosed, BreakerWarning, BreakerOpen, BreakerHalfOpen:
		return true
	default:
		return false
	}
}

// BreakerCause is why a breaker left the closed state.
type BreakerCause string

// Breaker causes.
const (
	// CauseNone: the breaker is closed.
	CauseNone BreakerCause = ""
	// CauseHardBounceRate: the hard-bounce rate passed its threshold.
	CauseHardBounceRate BreakerCause = "hard_bounce_rate"
	// CauseComplaintRate: the complaint rate passed its threshold.
	CauseComplaintRate BreakerCause = "complaint_rate"
	// CauseVolumeSpike: the hourly volume jumped far above the
	// organization's baseline.
	CauseVolumeSpike BreakerCause = "volume_spike"
	// CauseOperator: a platform operator set the state.
	CauseOperator BreakerCause = "operator"
	// CauseDMARCFailures: DMARC aggregate reports show mail from the
	// platform's own egress IPs failing DMARC (docs/DELIVERABILITY.md §7).
	// It only ever warns: the reports are unauthenticated and arrive a day
	// late, so they never pause sending.
	CauseDMARCFailures BreakerCause = "dmarc_failures"
)

// Breaker is the stored state of one subject's circuit breaker.
type Breaker struct {
	// Subject is what the breaker guards.
	Subject ReputationSubject
	// State is the current state.
	State BreakerState
	// Cause is why the breaker is not closed.
	Cause BreakerCause
	// Since is when the breaker entered State.
	Since time.Time
	// CooldownUntil is when an open breaker may move to half-open; for a
	// warning of cause CauseDMARCFailures, until when the warning holds.
	CooldownUntil time.Time
	// Trips counts trips within the trip memory; it lengthens the
	// cool-down and, at the review threshold, requires review.
	Trips int
	// LastTripAt is the time of the last trip.
	LastTripAt time.Time
	// ReviewRequired keeps an open breaker open until a platform operator
	// resets it.
	ReviewRequired bool
	// ExemptUntil suspends the volume anomaly detector until then (set by
	// an operator who released a hold).
	ExemptUntil time.Time
	// Probe holds the outcomes observed while half-open.
	Probe OutcomeCounts
	// Version is the optimistic-concurrency version; 0 for a breaker that
	// was never stored.
	Version int64
}

// Paused reports whether the breaker refuses sends at now: open, and
// either review is required or the cool-down has not ended. An open
// breaker past its cool-down behaves as half-open until it is moved there.
func (b Breaker) Paused(now time.Time) bool {
	return b.State == BreakerOpen && (b.ReviewRequired || now.Before(b.CooldownUntil))
}

// Throttled reports whether sends pass at the reduced half-open rate at
// now.
func (b Breaker) Throttled(now time.Time) bool {
	return b.State == BreakerHalfOpen || (b.State == BreakerOpen && !b.Paused(now))
}

// ClosedBreaker is the state of a subject without a stored breaker.
func ClosedBreaker(s ReputationSubject) Breaker {
	return Breaker{Subject: s, State: BreakerClosed}
}

// MaxBreakersPerOrg bounds the breakers listed for one organization.
const MaxBreakersPerOrg = 256

// BreakerChange is one breaker transition.
type BreakerChange struct {
	// Breaker is the breaker after the change.
	Breaker Breaker
	// From is the state before the change.
	From BreakerState
	// At is when the change happened.
	At time.Time
}
