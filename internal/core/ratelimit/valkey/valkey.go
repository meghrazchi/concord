// Package valkey is the Valkey driver of ports.RateLimiter
// (CONCORD_RATELIMIT_DRIVER=valkey, ADR-004). Counters are shared by every
// replica, so limits hold across the fleet.
//
// The limiter itself (the one-round-trip fixed-window Lua script, the lazy
// connection, the call timeout and the failure breaker) lives in
// internal/platform/ratelimit/valkey, so the public edge of concord-api
// shares it without importing the Mail Core (ADR-013). This package adapts
// it to the port: arguments and decisions become ports types, and errors
// become model errors.
//
// Failures fail closed: a server that is down, slow or answering errors is
// model.ErrUnavailable, which the policy engine turns into a refusal.
//
// Each policy gate is a separate Allow, so a send makes up to four round
// trips and units consumed by an earlier gate are not returned when a later
// one refuses (see ADR-004, amendment 2026-12).
package valkey

import (
	"context"
	"errors"

	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	pvalkey "github.com/meghrazchi/concord/internal/platform/ratelimit/valkey"
)

// Name is the driver name used in CONCORD_RATELIMIT_DRIVER.
const Name = "valkey"

// Settings shared with the platform limiter.
const (
	// DefaultPrefix namespaces every key.
	DefaultPrefix = pvalkey.DefaultPrefix
	// MaxPoolSize caps Config.PoolSize.
	MaxPoolSize = pvalkey.MaxPoolSize
	// HealthKey is the key (after Prefix) that Ping writes.
	HealthKey = pvalkey.HealthKey
)

// Config configures the driver (see the platform limiter).
type Config = pvalkey.Config

// Security describes the connection's protection, for configuration rules.
type Security = pvalkey.Security

// ParseURL checks raw and reports its security properties. Errors are
// model.ErrInvalid and never include the URL (it may hold a password).
func ParseURL(raw string) (Security, error) {
	s, err := pvalkey.ParseURL(raw)
	return s, translate(err)
}

// Limiter implements ports.RateLimiter and ports.Pinger on Valkey. It is safe
// for concurrent use.
type Limiter struct {
	l *pvalkey.Limiter
}

var (
	_ ports.RateLimiter = (*Limiter)(nil)
	_ ports.Pinger      = (*Limiter)(nil)
)

// New validates cfg and returns a limiter reading time from clk. It does not
// connect: the first call does.
func New(cfg Config, clk ports.Clock) (*Limiter, error) {
	if clk == nil {
		return nil, errors.New("ratelimit valkey: a clock is required")
	}
	l, err := pvalkey.New(cfg, clk)
	if err != nil {
		return nil, translate(err)
	}
	return &Limiter{l: l}, nil
}

// Allow implements ports.RateLimiter.
func (l *Limiter) Allow(ctx context.Context, key string, limit ports.RateLimit, n int) (ports.RateDecision, error) {
	d, err := l.l.Allow(ctx, key, pvalkey.Limit{Limit: limit.Limit, Window: limit.Window}, n)
	if err != nil {
		return ports.RateDecision{}, translate(err)
	}
	return ports.RateDecision{Allowed: d.Allowed, Remaining: d.Remaining, ResetAt: d.ResetAt, RetryAfter: d.RetryAfter}, nil
}

// Run calls fn with the limiter's client under the same call timeout and
// failure breaker as Allow, so other Valkey-backed core drivers (the
// reputation store) share one connection pool and fail closed together.
// Errors from fn are model.ErrUnavailable unless the caller's ctx ended.
func (l *Limiter) Run(ctx context.Context, fn func(ctx context.Context, c vk.Client) error) error {
	return translate(l.l.Run(ctx, fn))
}

// Ping implements ports.Pinger. It runs the rate-limit script on HealthKey,
// so it checks the write path, and it neither waits for nor feeds the
// breaker.
func (l *Limiter) Ping(ctx context.Context) error { return translate(l.l.Ping(ctx)) }

// Close releases the connections. Calls after Close fail.
func (l *Limiter) Close() { l.l.Close() }

// translated keeps the platform error's text and chain and adds the model
// sentinel, so errors.Is matches both.
type translated struct {
	sentinel error
	err      error
}

func (e *translated) Error() string   { return e.err.Error() }
func (e *translated) Unwrap() []error { return []error{e.sentinel, e.err} }

// translate maps the platform limiter's errors to model errors: ErrInvalid
// becomes a *model.ValidationError on the same field, ErrUnavailable
// becomes model.ErrUnavailable, and anything else (the caller's own
// cancellation) is returned as is.
func translate(err error) error {
	var inv *pvalkey.InvalidError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &inv):
		return model.Invalid(inv.Field, inv.Reason)
	case errors.Is(err, pvalkey.ErrUnavailable):
		return &translated{sentinel: model.ErrUnavailable, err: err}
	default:
		return err
	}
}
