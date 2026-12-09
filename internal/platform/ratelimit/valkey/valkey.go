// Package valkey is a fixed-window rate limiter shared by every replica
// through Valkey. It holds no Mail Core types, so both the Mail Core's
// ports.RateLimiter driver (internal/core/ratelimit/valkey,
// CONCORD_RATELIMIT_DRIVER=valkey, ADR-004) and adapters such as the public
// edge of concord-api (per-client-address limits) use the same script,
// connection handling and breaker.
//
// Each Allow is one round trip: a Lua script (EVALSHA, falling back to EVAL
// when the server answers NOSCRIPT) reads the window, decides and consumes
// atomically. The algorithm is a fixed window, not a sliding window or GCRA
// token bucket: the core's quotas are "N per hour/day" with a ResetAt that
// callers return as RateLimit-Reset and Retry-After, and the core's
// porttest.RunRateLimiterSuite checks that the window does not slide
// (ADR-031). A window is a hash {r: reset time in ms, u: units used} under
// Prefix+key whose TTL always ends at the window's reset, so idle keys
// disappear by themselves.
//
// Time comes from the injected clock.Clock and is sent to the script, so replicas
// must run NTP: a replica whose clock is skewed by s sees windows end s
// early or late. The server's TIME is not used so that tests can drive the
// clock.
//
// Every call is bounded by Config.Timeout; a server that is down, slow or
// answering errors is ErrUnavailable, and the caller decides how to fail
// (the core's policy engine refuses; the edge falls back to a per-replica
// limiter). After Config.BreakerThreshold consecutive failures the breaker
// opens and calls fail at once for Config.BreakerCooldown, then one call at
// a time probes the server until it answers. The client connects lazily, so
// an unreachable server shows in Ping (an advisory /readyz check) rather
// than failing startup. Keys, URLs and credentials are never put in errors.
//
// Ping runs the same script as Allow on a reserved key (HealthKey), so it
// fails whenever writes fail (for example OOM under noeviction) even though
// PING would answer. It bypasses the breaker and does not touch its count:
// a successful health check must not clear failures that callers are
// seeing.
//
// The limiter talks to one fixed address (ForceSingleClient). Sentinel and
// Cluster are not supported: URL query parameters other than db and
// skip_verify are refused, because valkey-go would otherwise build, for
// example, a Sentinel client whose sentinel connections have no TLS, no
// password and no dial timeout. In an HA deployment the URL must name an
// endpoint that always routes to the current primary; a demoted primary
// answers writes with READONLY, which fails until the endpoint moves.
package valkey

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Errors of the limiter. Every error it returns that is not the caller's own
// cancellation wraps one of them.
var (
	// ErrUnavailable: the server is down, slow, refusing or the breaker is
	// open. The caller decides whether to fail closed or fall back.
	ErrUnavailable = errors.New("unavailable")
	// ErrInvalid: a bad argument or configuration.
	ErrInvalid = errors.New("invalid argument")
)

// InvalidError is an ErrInvalid naming the offending field.
type InvalidError struct {
	// Field names the argument or setting ("valkey_url", "rate_limit").
	Field string
	// Reason says what is wrong, without echoing the value.
	Reason string
}

func (e *InvalidError) Error() string { return e.Field + ": " + e.Reason }

// Unwrap makes errors.Is(err, ErrInvalid) hold.
func (e *InvalidError) Unwrap() error { return ErrInvalid }

func invalid(field, reason string) error { return &InvalidError{Field: field, Reason: reason} }

// Limit is one fixed window: at most Limit units per Window.
type Limit struct {
	// Limit is the units allowed per window (> 0).
	Limit int
	// Window is the window length (> 0; sub-millisecond rounds up to 1ms).
	Window time.Duration
}

// Decision is the outcome of Allow.
type Decision struct {
	// Allowed reports whether the units were consumed.
	Allowed bool
	// Remaining is the units left in the window.
	Remaining int
	// ResetAt is when the window ends.
	ResetAt time.Time
	// RetryAfter is the wait until the window ends (denied calls only).
	RetryAfter time.Duration
}

// Defaults of Config.
const (
	DefaultPrefix           = "rl:"
	DefaultTimeout          = 100 * time.Millisecond
	DefaultDialTimeout      = 2 * time.Second
	DefaultPoolSize         = 4
	DefaultBreakerThreshold = 5
	DefaultBreakerCooldown  = time.Second
	// MaxPoolSize caps Config.PoolSize.
	MaxPoolSize = 256
)

// script is the fixed-window gate. KEYS[1] is the window hash; ARGV is now
// (ms), window (ms), limit and n, already validated by Allow. It returns
// {allowed (0|1), units used after the call, reset time (ms)}. A denied call
// writes nothing. Times stay below 2^53 ms, so Lua numbers are exact, and
// below 10^14 ms, so tostring (%.14g) stores them without loss.
const script = `
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local n = tonumber(ARGV[4])
local v = redis.call('HMGET', KEYS[1], 'r', 'u')
local reset = tonumber(v[1])
local used = tonumber(v[2])
if reset == nil or used == nil or now >= reset then
  reset = now + window
  used = 0
end
if used + n > limit then
  return {0, used, reset}
end
used = used + n
redis.call('HSET', KEYS[1], 'r', reset, 'u', used)
redis.call('PEXPIRE', KEYS[1], reset - now)
return {1, used, reset}
`

// maxMillis keeps now+window exact in the script (see script).
const maxMillis = 1e14

// HealthKey is the key (after Prefix) that Ping writes. Callers' keys
// start with a namespace ("org:", "edge:"), so it never collides with one.
const HealthKey = "_health"

// healthLimit is Ping's window: large enough never to deny.
var healthLimit = Limit{Limit: math.MaxInt32, Window: time.Second}

// allowedQuery lists the URL query parameters the driver accepts. Every other
// valkey-go parameter changes the client in ways the driver and the prod
// rules do not account for: master_set builds a Sentinel client whose
// sentinel connections ignore the URL's TLS and password, addr adds hosts,
// and the timeouts, retries, protocol and cache are set by Config.
var allowedQuery = map[string]bool{"db": true, "skip_verify": true}

// Config configures the driver.
type Config struct {
	// URL is the server URL: valkeys:// or rediss:// (TLS), valkey:// or
	// redis:// (plaintext), with optional user:password and /db. Required.
	URL string
	// PoolSize is the number of pipelined connections to the server,
	// rounded up to a power of two (0: DefaultPoolSize).
	PoolSize int
	// Timeout bounds one Allow or Ping (0: DefaultTimeout).
	Timeout time.Duration
	// DialTimeout bounds connecting (0: DefaultDialTimeout).
	DialTimeout time.Duration
	// Prefix namespaces every key (empty: DefaultPrefix).
	Prefix string
	// BreakerThreshold is the number of consecutive failures that opens the
	// breaker (0: DefaultBreakerThreshold).
	BreakerThreshold int
	// BreakerCooldown is how long an open breaker fails calls at once
	// (0: DefaultBreakerCooldown).
	BreakerCooldown time.Duration
}

func (c Config) withDefaults() Config {
	if c.PoolSize == 0 {
		c.PoolSize = DefaultPoolSize
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = DefaultDialTimeout
	}
	if c.Prefix == "" {
		c.Prefix = DefaultPrefix
	}
	if c.BreakerThreshold == 0 {
		c.BreakerThreshold = DefaultBreakerThreshold
	}
	if c.BreakerCooldown == 0 {
		c.BreakerCooldown = DefaultBreakerCooldown
	}
	return c
}

// Security describes the connection's protection, for configuration rules.
type Security struct {
	// TLS reports a valkeys:// or rediss:// URL.
	TLS bool
	// Auth reports a password in the URL.
	Auth bool
	// SkipVerify reports skip_verify, which disables certificate checks.
	SkipVerify bool
}

// ProdIssues lists why s is not acceptable when CONCORD_ENV=prod: the
// connection must use TLS with certificate checks and carry a password.
// It is empty when s is acceptable. Every service that talks to Valkey
// applies the same rules through it.
func (s Security) ProdIssues() []string {
	var out []string
	if !s.TLS {
		out = append(out, "must use TLS (valkeys:// or rediss://) when CONCORD_ENV=prod")
	}
	if !s.Auth {
		out = append(out, "must carry a password when CONCORD_ENV=prod")
	}
	if s.SkipVerify {
		out = append(out, "skip_verify is not allowed when CONCORD_ENV=prod")
	}
	return out
}

// ParseURL checks raw and reports its security properties. Errors never
// include the URL (it may hold a password).
func ParseURL(raw string) (Security, error) {
	opt, err := vk.ParseURL(raw)
	if err != nil {
		return Security{}, invalid("valkey_url", "is not a valid valkey:// or valkeys:// URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "unix" {
		return Security{}, invalid("valkey_url", "must use the valkey, valkeys, redis or rediss scheme")
	}
	for k := range u.Query() {
		if !allowedQuery[k] {
			// The parameter is not named: the URL may hold a password.
			return Security{}, invalid("valkey_url", "supports only the db and skip_verify query parameters (no Sentinel, Cluster or extra addresses)")
		}
	}
	if len(opt.InitAddress) != 1 || opt.Sentinel.MasterSet != "" {
		return Security{}, invalid("valkey_url", "must name exactly one server")
	}
	return Security{
		TLS:        opt.TLSConfig != nil,
		Auth:       opt.Password != "",
		SkipVerify: opt.TLSConfig != nil && opt.TLSConfig.InsecureSkipVerify,
	}, nil
}

// Validate checks c without connecting.
func (c Config) Validate() error {
	if _, err := ParseURL(c.URL); err != nil {
		return err
	}
	c = c.withDefaults()
	switch {
	case c.PoolSize < 1 || c.PoolSize > MaxPoolSize:
		return invalid("valkey_pool_size", "must be between 1 and "+strconv.Itoa(MaxPoolSize))
	case c.Timeout < 0 || c.DialTimeout < 0 || c.BreakerCooldown < 0:
		return invalid("valkey_timeout", "timeouts must not be negative")
	case c.BreakerThreshold < 1:
		return invalid("valkey_breaker_threshold", "must be positive")
	}
	return nil
}

// clientOption builds the valkey-go options from c (already validated).
func (c Config) clientOption() (vk.ClientOption, error) {
	opt, err := vk.ParseURL(c.URL)
	if err != nil {
		return vk.ClientOption{}, invalid("valkey_url", "is not a valid URL")
	}
	if opt.TLSConfig != nil && opt.TLSConfig.MinVersion < tls.VersionTLS12 {
		opt.TLSConfig.MinVersion = tls.VersionTLS12
	}
	opt.Dialer.Timeout = c.DialTimeout
	// A connection that does not answer within a few call timeouts is
	// broken: closing it lets the client reconnect instead of queueing.
	opt.ConnWriteTimeout = max(10*c.Timeout, time.Second)
	opt.PipelineMultiplex = bits.Len(uint(c.PoolSize - 1)) // 2^n >= PoolSize
	// Client-side caching needs CLIENT TRACKING and buys nothing for writes;
	// retries could consume twice.
	opt.DisableCache = true
	opt.DisableRetry = true
	opt.ForceSingleClient = true
	opt.Sentinel = vk.SentinelOption{} // refused by ParseURL; never inherited
	opt.ClientName = "concord-ratelimit"
	return opt, nil
}

// Limiter is the shared fixed-window limiter. It is safe for concurrent
// use.
type Limiter struct {
	cfg    Config
	opt    vk.ClientOption
	clock  clock.Clock
	script *vk.Lua
	dial   func(vk.ClientOption) (vk.Client, error)

	mu      sync.Mutex // guards pending and closed
	pending *dialing   // the connect in progress, if any
	closed  bool
	client  atomic.Pointer[vk.Client]

	failures  atomic.Int64
	openUntil atomic.Int64 // unix ns; the breaker is open before it
	probing   atomic.Bool
}

// New validates cfg and returns a limiter reading time from clk. It does not
// connect: the first call does.
func New(cfg Config, clk clock.Clock) (*Limiter, error) {
	if clk == nil {
		return nil, errors.New("ratelimit valkey: a clock is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()
	opt, err := cfg.clientOption()
	if err != nil {
		return nil, err
	}
	return &Limiter{cfg: cfg, opt: opt, clock: clk, script: vk.NewLuaScript(script), dial: vk.NewClient}, nil
}

// Allow consumes n units of key's window if they fit. Errors: ErrInvalid
// for an empty key, a non-positive limit, window or n, or n > limit;
// ErrUnavailable (see the package doc).
func (l *Limiter) Allow(ctx context.Context, key string, limit Limit, n int) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, fmt.Errorf("ratelimit valkey: %w", err)
	}
	if key == "" || n <= 0 || limit.Limit <= 0 || limit.Window <= 0 || n > limit.Limit {
		return Decision{}, invalid("rate_limit", "key, a positive limit and window, and 0 < n <= limit are required")
	}
	nowMs := l.clock.Now().UnixMilli()
	// Sub-millisecond windows round up so that a window never has length 0.
	windowMs := (limit.Window + time.Millisecond - 1).Milliseconds()
	if nowMs < 0 || nowMs+windowMs >= maxMillis {
		return Decision{}, invalid("rate_limit", errOutOfRange.Error())
	}
	var res []int64
	err := l.do(ctx, func(ctx context.Context, c vk.Client) error {
		var err error
		res, err = l.exec(ctx, c, key, limit, n)
		return err
	})
	if err != nil {
		return Decision{}, err
	}
	used, resetMs := int(res[1]), res[2]
	resetAt := time.UnixMilli(resetMs).UTC()
	d := Decision{Allowed: res[0] == 1, Remaining: max(limit.Limit-used, 0), ResetAt: resetAt}
	if !d.Allowed {
		d.RetryAfter = time.Duration(resetMs-nowMs) * time.Millisecond
	}
	return d, nil
}

// Run calls fn with the limiter's client under the same call timeout and
// failure breaker as Allow, so other Valkey users (the core's reputation
// store) share one connection pool and fail together.
// Errors from fn are ErrUnavailable unless the caller's ctx ended.
func (l *Limiter) Run(ctx context.Context, fn func(ctx context.Context, c vk.Client) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("ratelimit valkey: %w", err)
	}
	return l.do(ctx, fn)
}

// Ping returns nil when the server is usable. It runs the rate-limit
// script on HealthKey, so it checks the write path, and it neither waits for nor feeds the
// breaker (see the package doc).
func (l *Limiter) Ping(ctx context.Context) error {
	return l.call(ctx, func(ctx context.Context, c vk.Client) error {
		_, err := l.exec(ctx, c, HealthKey, healthLimit, 1)
		return err
	})
}

// exec runs the script for key and returns its three-value reply.
func (l *Limiter) exec(ctx context.Context, c vk.Client, key string, limit Limit, n int) ([]int64, error) {
	nowMs := l.clock.Now().UnixMilli()
	windowMs := (limit.Window + time.Millisecond - 1).Milliseconds()
	if nowMs < 0 || nowMs+windowMs >= maxMillis {
		return nil, errOutOfRange
	}
	vals, err := l.script.Exec(ctx, c, []string{l.cfg.Prefix + key}, []string{
		strconv.FormatInt(nowMs, 10), strconv.FormatInt(windowMs, 10),
		strconv.Itoa(limit.Limit), strconv.Itoa(n),
	}).AsIntSlice()
	if err != nil {
		return nil, err //nolint:wrapcheck // callers wrap it as ErrUnavailable
	}
	if len(vals) != 3 {
		return nil, errors.New("unexpected script reply")
	}
	return vals, nil
}

// errOutOfRange is the clock or window beyond what the script keeps exact.
var errOutOfRange = errors.New("the clock or window is out of range")

// Close releases the connections. Calls after Close fail.
func (l *Limiter) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	if c := l.client.Swap(nil); c != nil {
		(*c).Close()
	}
}

// errBreakerOpen is the cause of calls refused by the open breaker.
var errBreakerOpen = errors.New("circuit open after repeated failures")

// do runs fn through call under the breaker: a success closes it, an
// ErrUnavailable failure counts toward opening it, and the caller's own
// cancellation does neither.
func (l *Limiter) do(ctx context.Context, fn func(context.Context, vk.Client) error) error {
	probe, err := l.admit()
	if err != nil {
		return err
	}
	if probe {
		defer l.probing.Store(false)
	}
	err = l.call(ctx, fn)
	switch {
	case err == nil:
		l.failures.Store(0)
	case errors.Is(err, ErrUnavailable):
		if l.failures.Add(1) >= int64(l.cfg.BreakerThreshold) {
			l.openUntil.Store(l.clock.Now().Add(l.cfg.BreakerCooldown).UnixNano())
		}
	}
	return err
}

// call runs fn with a connected client under the call timeout, without the
// breaker. Every failure that is not the caller's own cancellation is
// ErrUnavailable.
func (l *Limiter) call(ctx context.Context, fn func(context.Context, vk.Client) error) error {
	cctx, cancel := context.WithTimeout(ctx, l.cfg.Timeout)
	c, err := l.connect(cctx)
	if err == nil {
		err = fn(cctx, c)
	}
	cancel()
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		// The caller gave up: not the server's fault.
		return fmt.Errorf("ratelimit valkey: %w", ctx.Err())
	default:
		return fmt.Errorf("ratelimit valkey: %w: %s", ErrUnavailable, describe(err))
	}
}

// admit applies the breaker: closed lets every call through; open refuses
// until the cooldown ends; after it, one call at a time probes (probe is
// then true and the caller must clear l.probing).
func (l *Limiter) admit() (probe bool, err error) {
	if l.failures.Load() < int64(l.cfg.BreakerThreshold) {
		return false, nil
	}
	if l.clock.Now().UnixNano() < l.openUntil.Load() || !l.probing.CompareAndSwap(false, true) {
		return false, fmt.Errorf("ratelimit valkey: %w: %w", ErrUnavailable, errBreakerOpen)
	}
	return true, nil
}

// dialing is a connect in progress; done closes when err is set.
type dialing struct {
	done chan struct{}
	err  error
}

// errClosed is returned after Close.
var errClosed = errors.New("limiter closed")

// connect returns the client, creating it on first use (and again after a
// failed attempt). Concurrent callers share one attempt, each waiting no
// longer than its own ctx; the attempt itself is bounded by DialTimeout.
func (l *Limiter) connect(ctx context.Context) (vk.Client, error) {
	if c := l.client.Load(); c != nil {
		return *c, nil
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, errClosed
	}
	if c := l.client.Load(); c != nil {
		l.mu.Unlock()
		return *c, nil
	}
	d := l.pending
	if d == nil {
		d = &dialing{done: make(chan struct{})}
		l.pending = d
		go l.dialOnce(d)
	}
	l.mu.Unlock()
	select {
	case <-d.done:
		if d.err != nil {
			return nil, d.err
		}
		if c := l.client.Load(); c != nil {
			return *c, nil
		}
		return nil, errClosed
	case <-ctx.Done():
		return nil, fmt.Errorf("connect: %w", ctx.Err())
	}
}

// dialOnce runs the connect attempt.
func (l *Limiter) dialOnce(attempt *dialing) {
	client, err := l.dial(l.opt)
	l.mu.Lock()
	switch {
	case err != nil:
		attempt.err = fmt.Errorf("connect: %w", err)
	case l.closed:
		client.Close()
		attempt.err = errClosed
	default:
		l.client.Store(&client)
	}
	l.pending = nil
	l.mu.Unlock()
	close(attempt.done)
}

// describe summarizes err without echoing server replies verbatim (they
// could quote a key).
func describe(err error) string {
	var verr *vk.ValkeyError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errClosed):
		return "closed"
	case errors.Is(err, errOutOfRange):
		return "clock out of range"
	case errors.As(err, &verr):
		if verr.IsNoScript() {
			return "script not loaded"
		}
		return "server error"
	default:
		return "connection error"
	}
}
