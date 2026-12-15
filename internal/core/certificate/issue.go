package certificate

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Outcome says whether the caller may order a certificate.
type Outcome string

// Outcomes of Begin.
const (
	OutcomeGranted       Outcome = "granted"
	OutcomeNotAuthorized Outcome = "not_authorized"
	OutcomeLeaseHeld     Outcome = "lease_held"
	OutcomeBackoff       Outcome = "backoff"
	OutcomeRateLimited   Outcome = "rate_limited"
	OutcomeNotNeeded     Outcome = "not_needed"
)

// Grant is the result of Begin.
type Grant struct {
	// Outcome says whether the caller holds the lease.
	Outcome Outcome
	// LeaseID is the lease to present to Complete or Fail (granted only).
	LeaseID string
	// LeaseUntil is the lease's end (granted only).
	LeaseUntil time.Time
	// RetryAfter is when to try again (backoff, rate limit, held lease).
	RetryAfter time.Time
	// Refusal is the reason behind OutcomeNotAuthorized.
	Refusal model.CertificateRefusal
}

const (
	orderWindowShort = 3 * time.Hour
	orderWindowWeek  = 7 * 24 * time.Hour
)

// Begin takes the issuance lease of host for one order. It refuses a host the
// core does not allow (removing any certificate it held), one whose
// certificate does not need renewing, one in backoff or leased by another
// replica, and one whose ACME rate limits are used up. Errors are
// infrastructure failures.
func (s *Service) Begin(ctx context.Context, host string) (Grant, error) {
	grant, err := s.takeLease(ctx, host)
	if err == nil {
		s.metrics.order(ctx, string(grant.Outcome), "")
	}
	return grant, err
}

func (s *Service) takeLease(ctx context.Context, host string) (Grant, error) {
	decision, err := s.Authorize(ctx, host)
	if err != nil {
		return Grant{}, err
	}
	if !decision.Allowed {
		return Grant{Outcome: OutcomeNotAuthorized, Refusal: decision.Refusal}, nil
	}
	now := s.clock.Now()
	var current model.Certificate
	err = s.tx.InTenantTx(ctx, decision.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Certificates.WantCertificate(ctx, decision.OrgID, decision.DomainID, host, decision.Purpose, now); err != nil {
			return fmt.Errorf("want: %w", err)
		}
		var err error
		current, err = tx.Certificates.GetCertificate(ctx, decision.OrgID, host)
		return wrapStore("get", err)
	})
	if err != nil {
		return Grant{}, fmt.Errorf("certificate: begin: %w", err)
	}
	switch {
	case current.ValidAt(now) && current.NotAfter.After(now.Add(s.cfg.RenewBefore)):
		return Grant{Outcome: OutcomeNotNeeded}, nil
	case current.NextAttemptAt.After(now):
		return Grant{Outcome: OutcomeBackoff, RetryAfter: current.NextAttemptAt}, nil
	case current.LeaseHeldAt(now):
		return Grant{Outcome: OutcomeLeaseHeld, RetryAfter: current.LeaseUntil}, nil
	}
	if retry, limited, err := s.spendOrder(ctx, host, now); err != nil {
		return Grant{}, err
	} else if limited {
		return Grant{Outcome: OutcomeRateLimited, RetryAfter: retry}, nil
	}
	leaseID := rand.Text()
	until := now.Add(s.cfg.LeaseTTL)
	err = s.tx.InTenantTx(ctx, decision.OrgID, func(ctx context.Context, tx ports.Stores) error {
		return tx.Certificates.LeaseCertificate(ctx, decision.OrgID, host, leaseID, now, until)
	})
	switch {
	case errors.Is(err, model.ErrConflict):
		return Grant{Outcome: OutcomeLeaseHeld, RetryAfter: now.Add(s.cfg.LeaseTTL)}, nil
	case err != nil:
		return Grant{}, fmt.Errorf("certificate: lease: %w", err)
	}
	return Grant{Outcome: OutcomeGranted, LeaseID: leaseID, LeaseUntil: until}, nil
}

// spendOrder spends one order of the platform's ACME budget: the per-
// registered-domain weekly limit first, then the account-wide three-hour
// limit, so a domain that is out of budget does not use up the account's.
func (s *Service) spendOrder(ctx context.Context, host string, now time.Time) (retryAfter time.Time, limited bool, err error) {
	// The registered domain is hashed: the limiter key names a customer
	// domain otherwise.
	sum := sha256.Sum256([]byte(registeredDomain(host)))
	limits := []struct {
		key   string
		limit ports.RateLimit
	}{
		{"certificate:domain:" + hex.EncodeToString(sum[:8]) + ":week", ports.RateLimit{Limit: s.cfg.OrdersPerDomainPerWeek, Window: orderWindowWeek}},
		{"certificate:orders:3h", ports.RateLimit{Limit: s.cfg.OrdersPer3Hours, Window: orderWindowShort}},
	}
	for _, l := range limits {
		decision, err := s.limiter.Allow(ctx, l.key, l.limit, 1)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("certificate: rate limit: %w", err)
		}
		if !decision.Allowed {
			return now.Add(decision.RetryAfter), true, nil
		}
	}
	return time.Time{}, false, nil
}

// Complete validates an issued certificate and stores it under the lease:
// the leaf must name exactly host (see ParseIssued), the key must match it,
// and the private key is sealed before it reaches the store. For the
// tracking host it also marks the domain's certificate ready. Errors:
// model.ErrInvalid for a certificate that fails validation (the lease stays
// held, so the caller reports Fail); model.ErrConflict when the lease is not
// the caller's.
func (s *Service) Complete(ctx context.Context, host, leaseID, chainPEM, keyPEM string) (time.Time, error) {
	notAfter, err := s.storeIssued(ctx, host, leaseID, chainPEM, keyPEM)
	if err != nil {
		return time.Time{}, err
	}
	s.metrics.order(ctx, "issued", "")
	return notAfter, nil
}

func (s *Service) storeIssued(ctx context.Context, host, leaseID, chainPEM, keyPEM string) (time.Time, error) {
	decision, err := s.Authorize(ctx, host)
	if err != nil {
		return time.Time{}, err
	}
	if !decision.Allowed {
		return time.Time{}, fmt.Errorf("certificate: the host is not authorized: %w", model.ErrNotFound)
	}
	now := s.clock.Now()
	leaf, err := ParseIssued(host, chainPEM, keyPEM, now)
	if err != nil {
		return time.Time{}, err
	}
	sealed, err := s.keys.Encrypt(ctx, []byte(keyPEM), model.CertificateKeyAAD(decision.OrgID, host))
	if err != nil {
		return time.Time{}, fmt.Errorf("certificate: seal key: %w", err)
	}
	err = s.tx.InTenantTx(ctx, decision.OrgID, func(ctx context.Context, tx ports.Stores) error {
		issued := model.IssuedCertificate{ChainPEM: chainPEM, KeySealed: sealed, NotBefore: leaf.NotBefore.UTC(), NotAfter: leaf.NotAfter.UTC(), At: now}
		if err := tx.Certificates.SaveCertificate(ctx, decision.OrgID, host, leaseID, issued); err != nil {
			return fmt.Errorf("save: %w", err)
		}
		if decision.Purpose == model.CertificateTracking {
			return s.setTrackingReady(ctx, tx, decision.OrgID, decision.DomainID, true)
		}
		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("certificate: complete: %w", err)
	}
	return leaf.NotAfter.UTC(), nil
}

// Fail records a failed order, releases the lease and schedules the next
// attempt: exponential from BackoffBase to BackoffMax in the number of
// failures, and at least RateLimitedBackoff after an ACME rate limit. A
// tracking host whose certificate is no longer valid loses its readiness.
func (s *Service) Fail(ctx context.Context, host, leaseID string, failure model.CertificateFailure) (time.Time, error) {
	if !failure.Valid() {
		failure = model.FailureOther
	}
	decision, err := s.Decide(ctx, host)
	if err != nil {
		return time.Time{}, err
	}
	if !decision.Allowed {
		// Nothing to schedule: the host is gone. Remove what is left.
		return time.Time{}, s.revoke(ctx, host)
	}
	now := s.clock.Now()
	var next time.Time
	err = s.tx.InTenantTx(ctx, decision.OrgID, func(ctx context.Context, tx ports.Stores) error {
		current, err := tx.Certificates.GetCertificate(ctx, decision.OrgID, host)
		if err != nil {
			return fmt.Errorf("get: %w", err)
		}
		wait := s.backoff(current.Failures + 1)
		if failure == model.FailureACMERateLimited {
			wait = max(wait, s.cfg.RateLimitedBackoff)
		}
		next = now.Add(wait)
		if err := tx.Certificates.FailCertificate(ctx, decision.OrgID, host, leaseID, model.CertificateFailureRecord{Failure: failure, NextAttemptAt: next}); err != nil {
			return fmt.Errorf("record: %w", err)
		}
		if decision.Purpose == model.CertificateTracking && !current.ValidAt(now) {
			return s.setTrackingReady(ctx, tx, decision.OrgID, decision.DomainID, false)
		}
		return nil
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("certificate: fail: %w", err)
	}
	s.metrics.order(ctx, "failed", string(failure))
	return next, nil
}

// backoff is BackoffBase doubled per failure after the first, at most
// BackoffMax.
func (s *Service) backoff(failures int) time.Duration {
	wait := s.cfg.BackoffBase
	for i := 1; i < failures && wait < s.cfg.BackoffMax; i++ {
		wait *= 2
	}
	return min(wait, s.cfg.BackoffMax)
}

// Fetched is a certificate for the edge to serve.
type Fetched struct {
	// ChainPEM is the chain, leaf first.
	ChainPEM string
	// KeyPEM is the private key. Never log it.
	KeyPEM string
	// NotAfter is the leaf's expiry.
	NotAfter time.Time
}

// Fetch returns the certificate and decrypted key of an authorized host.
// Errors: model.ErrNotFound for a host that is refused (its certificate is
// removed) or has no valid certificate, with the same answer for both.
func (s *Service) Fetch(ctx context.Context, host string) (Fetched, error) {
	decision, err := s.Authorize(ctx, host)
	if err != nil {
		return Fetched{}, err
	}
	if !decision.Allowed {
		return Fetched{}, fmt.Errorf("certificate: %w", model.ErrNotFound)
	}
	var current model.Certificate
	err = s.tx.InTenantTx(ctx, decision.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		current, err = tx.Certificates.GetCertificate(ctx, decision.OrgID, host)
		return wrapStore("get", err)
	})
	if err != nil {
		return Fetched{}, fmt.Errorf("certificate: fetch: %w", err)
	}
	if !current.ValidAt(s.clock.Now()) {
		return Fetched{}, fmt.Errorf("certificate: %w", model.ErrNotFound)
	}
	key, err := s.keys.Decrypt(ctx, current.KeySealed, model.CertificateKeyAAD(decision.OrgID, host))
	if err != nil {
		return Fetched{}, fmt.Errorf("certificate: open key: %w", err)
	}
	return Fetched{ChainPEM: current.ChainPEM, KeyPEM: string(key), NotAfter: current.NotAfter}, nil
}

// MaxWork bounds one work list.
const MaxWork = 100

// Work lists the hosts that need an order: allowed hosts without a
// certificate and those inside the renewal window, not in backoff and not
// leased. A host the core no longer allows is removed and left out.
func (s *Service) Work(ctx context.Context, limit int) ([]model.CertificateWork, error) {
	if !s.cfg.Enabled {
		return nil, nil
	}
	limit = min(max(limit, 1), MaxWork)
	now := s.clock.Now()
	rows, err := s.certs.ListCertificateWork(ctx, now, now.Add(s.cfg.RenewBefore), limit)
	if err != nil {
		return nil, fmt.Errorf("certificate: work: %w", err)
	}
	out := rows[:0]
	for _, row := range rows {
		decision, err := s.Authorize(ctx, row.Host)
		if err != nil {
			return nil, err
		}
		if decision.Allowed {
			out = append(out, row)
		}
	}
	return out, nil
}

// wrapStore adds the step to a store error, keeping nil and the sentinels.
func wrapStore(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}
