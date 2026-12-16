package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	pvalkey "github.com/meghrazchi/concord/internal/platform/ratelimit/valkey"
)

// SharedLimiter is a fleet-wide fixed-window limiter: the platform Valkey
// limiter (internal/platform/ratelimit/valkey), the same script the Mail
// Core's quotas run on. The edge calls it directly rather than through a
// core RPC, so a flood at the public edge costs one Valkey round trip per
// request and never reaches the core (ADR-013 keeps tenant state in the
// core; a per-address counter is not tenant state).
type SharedLimiter interface {
	// Allow consumes n units of key's window if they fit.
	Allow(ctx context.Context, key string, limit pvalkey.Limit, n int) (pvalkey.Decision, error)
}

// edgeKeyPrefix namespaces the edge's keys in the shared limiter.
const edgeKeyPrefix = "edge:ip:"

// fallbackMetric counts requests decided by the per-replica limiter because
// the shared one failed.
const fallbackMetric = "concord_edge_ratelimit_fallback_total"

// edgeLimiter decides edge requests: on the shared limiter when there is
// one, else (and whenever it fails) on the per-replica token bucket. The
// fallback neither fails open (every client keeps a bucket per replica) nor
// takes the edge down; it is counted so an alert can fire.
type edgeLimiter struct {
	// scope is put before the client address in the limiter's keys, so two
	// limiters with different limits never share a counter.
	scope     string
	shared    SharedLimiter
	window    pvalkey.Limit
	local     *limiter
	now       func() time.Time
	fallbacks metric.Int64Counter
}

func newEdgeLimiter(scope string, cfg RateLimit, now func() time.Time, shared SharedLimiter, meter metric.Meter) (*edgeLimiter, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("edge")
	}
	fallbacks, err := meter.Int64Counter(fallbackMetric,
		metric.WithDescription("Edge requests rate-limited per replica because the shared (Valkey) limiter failed, by reason."),
		metric.WithUnit("{request}"))
	if err != nil {
		return nil, fmt.Errorf("httpapi: edge metric: %w", err)
	}
	return &edgeLimiter{
		scope: scope, shared: shared, window: sharedWindow(cfg), local: newLimiter(cfg, now), now: now, fallbacks: fallbacks,
	}, nil
}

// sharedWindow turns the token bucket into the fixed window with the same
// burst and long-run rate: Burst requests per Burst/Rate seconds (20 per
// 10s for the default). A client can at most double the burst across a
// window boundary, which the bucket does not allow, but the sustained rate
// is the same. The window is at least one second.
func sharedWindow(cfg RateLimit) pvalkey.Limit {
	w := time.Duration(float64(cfg.Burst) / cfg.Rate * float64(time.Second))
	return pvalkey.Limit{Limit: cfg.Burst, Window: max(w, time.Second)}
}

// clientKey is the shared limiter's key of a client address: a hash, so
// the counters do not hold raw addresses (data minimization; a hash of an
// IPv4 address can be reversed by trying them all, which the 10-second TTL
// makes moot).
func clientKey(host string) string {
	sum := sha256.Sum256([]byte(host))
	return edgeKeyPrefix + hex.EncodeToString(sum[:16])
}

func (l *edgeLimiter) allow(ctx context.Context, host string) decision {
	if l.shared != nil {
		d, err := l.shared.Allow(ctx, clientKey(host), l.window, 1)
		if err == nil {
			return l.fromShared(d)
		}
		reason := "error"
		if errors.Is(err, pvalkey.ErrUnavailable) {
			reason = "unavailable"
		}
		l.fallbacks.Add(context.WithoutCancel(ctx), 1, metric.WithAttributes(attribute.String("reason", reason)))
	}
	return l.local.allow("ip:" + host)
}

// fromShared converts a shared decision to the response headers' values.
func (l *edgeLimiter) fromShared(d pvalkey.Decision) decision {
	reset := max(0, int(math.Ceil(d.ResetAt.Sub(l.now()).Seconds())))
	out := decision{allowed: d.Allowed, limit: l.window.Limit, remaining: d.Remaining, resetSecs: reset}
	if !d.Allowed {
		out.retryAfter = max(1, int(math.Ceil(d.RetryAfter.Seconds())))
	}
	return out
}

// edgeRateLimit charges every request to its client address (the edge has
// no credentials) and answers 429 with Retry-After.
//
// Requests to a tracking host (links.<domain>) have their own, higher limit:
// mail providers fetch the open pixel of every message for all their users
// from a handful of proxy addresses.
func edgeRateLimit(general, tracking, webhook *edgeLimiter, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := general
		switch {
		case isTrackingHost(r.Host):
			l = tracking
		case r.URL.Path == billingWebhookPath:
			l = webhook
		}
		d := l.allow(r.Context(), l.scope+remoteHost(r))
		h := w.Header()
		h.Set("RateLimit-Limit", strconv.Itoa(d.limit))
		h.Set("RateLimit-Remaining", strconv.Itoa(d.remaining))
		h.Set("RateLimit-Reset", strconv.Itoa(d.resetSecs))
		if !d.allowed {
			h.Set("Retry-After", strconv.Itoa(d.retryAfter))
			edgeText(w, http.StatusTooManyRequests, "Too many requests; slow down.\n")
			return
		}
		next.ServeHTTP(w, r)
	})
}
