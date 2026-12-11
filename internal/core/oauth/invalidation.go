package oauth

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

	"github.com/meghrazchi/concord/internal/core/model"
)

// Cache coherence across core replicas.
//
// AuthenticateAccessToken caches a successful validation for CacheTTL (30 s)
// in each replica. A state change that must end a cached token (revoking a
// token or a grant, ending a client, suspending or deleting an organization)
// evicts the local cache synchronously and publishes a model.OAuthInvalidation
// on the invalidation bus after the change committed. Every replica subscribes
// (RunInvalidation) and evicts what the message names. This is the design of
// the credential cache (internal/core/credential/invalidation.go) on a
// separate bus channel, so a replica of an older release that does not know
// OAuth invalidations never receives one.
//
// Worst-case time a revoked token still authenticates on another replica:
//   - subscription healthy: the bus latency (milliseconds);
//   - the message was lost, or the publisher could not reach the bus: the
//     remaining CacheTTL, 30 s at most;
//   - this replica noticed its subscription dropped: DegradedCacheTTL (5 s)
//     from when the entry was cached, and the whole cache is dropped when the
//     subscription returns because messages may have been missed in between;
//   - the revoking replica is a release that predates this channel: the
//     remaining CacheTTL, until it is replaced.

// publishTimeout bounds one publish; the change has committed already, so a
// slow bus must not hold the caller.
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
	s.inval.resubMin, s.inval.resubMax = resubscribeMin, resubscribeMax
	var errs [5]error
	s.inval.published, errs[0] = meter.Int64Counter("concord_oauth_invalidations_published_total",
		metric.WithDescription("OAuth access token cache invalidations published to the other core replicas, by result."))
	s.inval.received, errs[1] = meter.Int64Counter("concord_oauth_invalidations_received_total",
		metric.WithDescription("OAuth access token cache invalidations received from the bus, by result (valid, invalid)."))
	s.inval.applied, errs[2] = meter.Int64Counter("concord_oauth_invalidations_applied_total",
		metric.WithDescription("Cached OAuth access tokens evicted by invalidations received from the bus."))
	s.inval.resyncs, errs[3] = meter.Int64Counter("concord_oauth_invalidation_resyncs_total",
		metric.WithDescription("Times the whole OAuth token cache was dropped because invalidations may have been missed."))
	if s.bus != nil {
		s.cache.setDegraded(true)
		_, errs[4] = meter.Int64ObservableGauge("concord_oauth_invalidation_subscribed",
			metric.WithDescription("1 while this replica receives OAuth token cache invalidations, else 0."),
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
		return fmt.Errorf("oauth: invalidation metrics: %w", err)
	}
	return nil
}

// cacheKey is the keyed digest of a presented access token under a
// per-process key, so the cache never holds a plain hash of a token.
func (s *Service) cacheKey(token string) cacheKey {
	mac := hmac.New(sha256.New, s.cacheMAC)
	mac.Write([]byte(token))
	var k cacheKey
	mac.Sum(k[:0])
	return k
}

func newCacheMAC(r io.Reader) ([]byte, error) {
	key := make([]byte, sha256.Size)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, fmt.Errorf("oauth: cache key: %w", err)
	}
	return key, nil
}

// invalidateToken drops one access token here at once and tells the other
// replicas to drop its grant's tokens (they cannot recompute the keyed
// digest). Call it after the token was revoked.
func (s *Service) invalidateToken(ctx context.Context, token string, grantID model.OAuthGrantID) {
	s.cache.invalidateKey(s.cacheKey(token))
	s.publishInvalidation(ctx, model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grantID})
}

// invalidateGrant drops every cached token of a grant here at once and tells
// the other replicas. Call it after the grant was revoked.
func (s *Service) invalidateGrant(ctx context.Context, grantID model.OAuthGrantID) {
	s.cache.invalidateGrant(grantID)
	s.publishInvalidation(ctx, model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grantID})
}

// InvalidateClient drops every cached token issued to a client here at once
// and tells the other replicas. Call it after the client was revoked or
// deleted.
func (s *Service) InvalidateClient(ctx context.Context, clientID model.OAuthClientID) {
	s.cache.invalidateClient(clientID)
	s.publishInvalidation(ctx, model.OAuthInvalidation{Scope: model.OAuthInvalidateClient, ClientID: clientID})
}

// InvalidateOrg drops every cached token acting in an organization here at
// once and tells the other replicas. Call it after the organization was
// suspended or its deletion was requested.
func (s *Service) InvalidateOrg(ctx context.Context, orgID model.OrgID) {
	s.cache.invalidateOrg(orgID)
	s.publishInvalidation(ctx, model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: orgID})
}

func (s *Service) publishInvalidation(ctx context.Context, inv model.OAuthInvalidation) {
	if s.bus == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publishTimeout)
	defer cancel()
	result := "ok"
	if err := s.bus.Publish(ctx, inv); err != nil {
		result = "error"
		s.d.Logger.WarnContext(ctx, "oauth invalidation not published; other replicas rely on the cache TTL",
			"scope", string(inv.Scope), "error", err)
	}
	s.inval.published.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// applyInvalidation evicts what a message from the bus names. A message that
// is malformed or names a scope this release does not know is counted,
// logged and dropped.
func (s *Service) applyInvalidation(inv model.OAuthInvalidation) {
	ctx := context.Background()
	if err := inv.Validate(); err != nil {
		s.inval.received.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "invalid")))
		s.d.Logger.WarnContext(ctx, "oauth invalidation dropped: malformed or unknown message")
		return
	}
	s.inval.received.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "valid")))
	var evicted int
	switch inv.Scope {
	case model.OAuthInvalidateGrant:
		evicted = s.cache.invalidateGrant(inv.GrantID)
	case model.OAuthInvalidateClient:
		evicted = s.cache.invalidateClient(inv.ClientID)
	case model.OAuthInvalidateOrg:
		evicted = s.cache.invalidateOrg(inv.OrgID)
	}
	s.inval.applied.Add(ctx, int64(evicted))
}

// setSubscriptionHealth is the bus's health callback. While unhealthy the
// cache serves only DegradedCacheTTL-old entries; when the subscription is
// (back) live the cache is dropped, because messages may have been missed.
func (s *Service) setSubscriptionHealth(ctx context.Context, healthy bool) {
	s.inval.mu.Lock()
	defer s.inval.mu.Unlock()
	was := s.inval.subscribed.Swap(healthy)
	if !healthy {
		s.cache.setDegraded(true)
		return
	}
	if !was {
		s.cache.clear()
		s.inval.resyncs.Add(ctx, 1)
	}
	s.cache.setDegraded(false)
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
				return fmt.Errorf("oauth: closing the invalidation subscription: %w", err)
			}
			return nil
		}
		s.setSubscriptionHealth(ctx, false)
		s.d.Logger.WarnContext(ctx, "oauth invalidation subscription failed; the cache is degraded until it succeeds", "error", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(delay*2, s.inval.resubMax)
	}
}
