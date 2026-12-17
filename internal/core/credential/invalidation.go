package credential

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Cache coherence across core replicas.
//
// Authenticate caches a successful verification for CacheTTL (30 s) in each
// replica. A state change that must end or narrow a cached authentication
// (today: revoking a credential; the same hooks serve an organization
// suspension or a scope change) invalidates the local cache synchronously
// and publishes a model.CredentialInvalidation on the invalidation bus after
// the transaction committed. Every replica subscribes (RunInvalidation) and
// evicts what the message names.
//
// Worst-case time a revoked key still authenticates on another replica:
//   - subscription healthy: the bus latency (milliseconds);
//   - the message was lost, or the publisher could not reach the bus: the
//     remaining CacheTTL, 30 s at most;
//   - this replica noticed its subscription dropped: DegradedCacheTTL (5 s)
//     from when the entry was cached, so older entries stop being served at
//     once, and the whole cache is dropped when the subscription returns
//     because messages may have been missed in between.

// publishTimeout bounds one publish; the revocation has committed already,
// so a slow bus must not hold the caller.
const publishTimeout = 2 * time.Second

// Resubscribe backoff of RunInvalidation.
const (
	resubscribeMin = time.Second
	resubscribeMax = 30 * time.Second
)

// invalidationState is the subscription state and the metrics.
type invalidationState struct {
	mu         sync.Mutex // serializes health transitions
	subscribed atomic.Bool
	resubMin   time.Duration
	resubMax   time.Duration
	published  metric.Int64Counter
	received   metric.Int64Counter
	applied    metric.Int64Counter
	resyncs    metric.Int64Counter
}

// initInvalidation registers the metrics and, when a bus is configured,
// starts the cache in degraded mode until the subscription is live.
func (s *Service) initInvalidation(meter metric.Meter) error {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("credential")
	}
	s.inval.resubMin, s.inval.resubMax = resubscribeMin, resubscribeMax
	var errs [5]error
	s.inval.published, errs[0] = meter.Int64Counter("concord_credential_invalidations_published_total",
		metric.WithDescription("Credential cache invalidations published to the other core replicas, by result."))
	s.inval.received, errs[1] = meter.Int64Counter("concord_credential_invalidations_received_total",
		metric.WithDescription("Credential cache invalidations received from the bus, by result (valid, invalid)."))
	s.inval.applied, errs[2] = meter.Int64Counter("concord_credential_invalidations_applied_total",
		metric.WithDescription("Cached authentications evicted by invalidations received from the bus."))
	s.inval.resyncs, errs[3] = meter.Int64Counter("concord_credential_invalidation_resyncs_total",
		metric.WithDescription("Times the whole cache was dropped because invalidations may have been missed."))
	if s.bus != nil {
		s.cache.setDegraded(true)
		_, errs[4] = meter.Int64ObservableGauge("concord_credential_invalidation_subscribed",
			metric.WithDescription("1 while this replica receives credential cache invalidations, else 0."),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				var v int64
				if s.inval.subscribed.Load() {
					v = 1
				}
				o.Observe(v)
				return nil
			}))
	}
	if err := errors.Join(errs[:]...); err != nil {
		return fmt.Errorf("credential: invalidation metrics: %w", err)
	}
	return nil
}

// cacheKey is the keyed digest of a presented secret under a per-process
// key, so the cache never holds a plain hash of a secret.
func (s *Service) cacheKey(secret string) [sha256.Size]byte {
	mac := hmac.New(sha256.New, s.cacheMAC)
	mac.Write([]byte(secret))
	var k [sha256.Size]byte
	mac.Sum(k[:0])
	return k
}

func newCacheMAC(r io.Reader) ([]byte, error) {
	key := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, fmt.Errorf("credential: cache key: %w", err)
	}
	return key, nil
}

// InvalidateCredential drops the cached authentication of one credential
// here at once and tells the other replicas. Call it after the transaction
// that changed the credential (revocation, scope or binding change) has
// committed. A failed publish is logged and counted, never returned: the
// change is committed and the other replicas' cache TTL bounds the delay.
func (s *Service) InvalidateCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) {
	s.cache.invalidate(id)
	s.publishInvalidation(ctx, model.CredentialInvalidation{OrgID: orgID, CredentialID: id})
}

// InvalidateOrg drops every cached authentication of an organization here
// at once and tells the other replicas. Call it after the transaction that
// suspended the organization or changed what all its credentials may do has
// committed.
func (s *Service) InvalidateOrg(ctx context.Context, orgID model.OrgID) {
	s.cache.invalidateOrg(orgID)
	s.publishInvalidation(ctx, model.CredentialInvalidation{OrgID: orgID})
}

func (s *Service) publishInvalidation(ctx context.Context, inv model.CredentialInvalidation) {
	if s.bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	result := "ok"
	if err := s.bus.Publish(ctx, inv); err != nil {
		result = "error"
		s.log.WarnContext(ctx, "credential invalidation not published; other replicas rely on the cache TTL",
			"org_id", string(inv.OrgID), "credential_id", string(inv.CredentialID), "error", err)
	}
	s.inval.published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// applyInvalidation evicts what a message from the bus names.
func (s *Service) applyInvalidation(inv model.CredentialInvalidation) {
	ctx := context.Background()
	if err := inv.Validate(); err != nil {
		s.inval.received.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "invalid")))
		s.log.WarnContext(ctx, "credential invalidation dropped: malformed message")
		return
	}
	s.inval.received.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "valid")))
	var evicted int
	if inv.WholeOrg() {
		evicted = s.cache.invalidateOrg(inv.OrgID)
	} else {
		evicted = s.cache.invalidate(inv.CredentialID)
	}
	s.inval.applied.Add(ctx, int64(evicted))
}

// setSubscriptionHealth is the bus's health callback. While unhealthy the
// cache serves only DegradedCacheTTL-old entries; when the subscription is
// (back) live the cache is dropped, because messages may have been missed.
// subscribed turns true only after that drop: a caller that waits for it
// must never see a resync still to come that clears what it caches next.
func (s *Service) setSubscriptionHealth(ctx context.Context, healthy bool) {
	s.inval.mu.Lock()
	defer s.inval.mu.Unlock()
	if !healthy {
		s.inval.subscribed.Store(false)
		s.cache.setDegraded(true)
		return
	}
	if !s.inval.subscribed.Load() {
		s.cache.clear()
		s.inval.resyncs.Add(ctx, 1)
	}
	s.cache.setDegraded(false)
	s.inval.subscribed.Store(true)
}

// RunInvalidation subscribes to the invalidation bus and applies what it
// delivers until ctx ends, resubscribing with backoff when the bus is
// unavailable. It returns nil at once when no bus is configured. While it is
// not subscribed the cache is degraded (see the comment at the top of this
// file).
func (s *Service) RunInvalidation(ctx context.Context) error {
	if s.bus == nil {
		return nil
	}
	delay := s.inval.resubMin
	for {
		sub, err := s.bus.Subscribe(ctx, s.applyInvalidation, func(healthy bool) { s.setSubscriptionHealth(ctx, healthy) })
		if err == nil {
			<-ctx.Done()
			s.setSubscriptionHealth(ctx, false)
			if err := sub.Close(); err != nil {
				return fmt.Errorf("credential: closing the invalidation subscription: %w", err)
			}
			return nil
		}
		s.setSubscriptionHealth(ctx, false)
		s.log.WarnContext(ctx, "credential invalidation subscription failed; the cache is degraded until it succeeds", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(delay*2, s.inval.resubMax)
	}
}
