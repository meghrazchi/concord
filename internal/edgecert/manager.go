package edgecert

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"golang.org/x/sync/singleflight"
)

// Defaults of Config.
const (
	DefaultAllowTTL        = 5 * time.Minute
	DefaultRefuseTTL       = time.Minute
	DefaultRefreshInterval = 10 * time.Minute
	DefaultReconcileEvery  = time.Minute
	DefaultWorkLimit       = 50
	DefaultOnDemandTimeout = 90 * time.Second
	// ExpiryWarning is the horizon of the "expiring soon" gauge (ADR-022: an
	// expiring certificate is alerted at 14 days).
	ExpiryWarning = 14 * 24 * time.Hour
	// MaxHostLength is the longest SNI name the edge looks at.
	MaxHostLength = 253
)

// Clock is the time source.
type Clock interface{ Now() time.Time }

// Config configures a Manager.
type Config struct {
	// AllowTTL and RefuseTTL bound how long the core's decision is reused;
	// a refusal is rechecked sooner, and removal takes effect within
	// AllowTTL.
	AllowTTL, RefuseTTL time.Duration
	// RefreshInterval is how often a served certificate is re-read from the
	// core, which picks up renewals and removals.
	RefreshInterval time.Duration
	// ReconcileEvery is the period of Run's work-list pass.
	ReconcileEvery time.Duration
	// WorkLimit is the work-list length per pass.
	WorkLimit int
	// OnDemandTimeout bounds an order started by a handshake.
	OnDemandTimeout time.Duration
}

func (c Config) withDefaults() Config {
	for _, field := range []struct {
		value *time.Duration
		fill  time.Duration
	}{
		{&c.AllowTTL, DefaultAllowTTL},
		{&c.RefuseTTL, DefaultRefuseTTL},
		{&c.RefreshInterval, DefaultRefreshInterval},
		{&c.ReconcileEvery, DefaultReconcileEvery},
		{&c.OnDemandTimeout, DefaultOnDemandTimeout},
	} {
		if *field.value <= 0 {
			*field.value = field.fill
		}
	}
	if c.WorkLimit <= 0 {
		c.WorkLimit = DefaultWorkLimit
	}
	return c
}

// Deps are the dependencies of Manager.
type Deps struct {
	// Core decides and stores.
	Core Core
	// Issuer orders certificates.
	Issuer Issuer
	// Clock is the time source.
	Clock Clock
	// Logger receives operational messages: never keys, never ACME text.
	Logger *slog.Logger
	// Meter records metrics; optional. Labels are fixed enumerations, never
	// a host or a domain.
	Meter metric.Meter
	// Config holds the timings.
	Config Config
}

type decisionEntry struct {
	allowed bool
	until   time.Time
}

type certEntry struct {
	cert      *tls.Certificate
	notAfter  time.Time
	refreshAt time.Time
}

// Manager serves certificates for customer hosts: it answers TLS handshakes
// (GetCertificate) and HTTP-01 challenges (Challenge), keeps an in-memory
// cache with the core as the source of truth, orders on demand, and renews
// ahead of expiry (Run, Reconcile).
type Manager struct {
	core   Core
	issuer Issuer
	clock  Clock
	log    *slog.Logger
	cfg    Config
	met    *metrics

	mu        sync.Mutex
	decisions map[string]decisionEntry
	certs     map[string]certEntry
	flight    singleflight.Group

	expiring atomic.Int64
}

// New returns a Manager.
func New(deps Deps) (*Manager, error) {
	if deps.Core == nil || deps.Issuer == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("edgecert: Core, Issuer, Clock and Logger are required")
	}
	manager := &Manager{
		core: deps.Core, issuer: deps.Issuer, clock: deps.Clock, log: deps.Logger, cfg: deps.Config.withDefaults(),
		decisions: map[string]decisionEntry{}, certs: map[string]certEntry{},
	}
	met, err := newMetrics(deps.Meter, &manager.expiring)
	if err != nil {
		return nil, err
	}
	manager.met = met
	return manager, nil
}

// normalizeHost lower-cases a Host or SNI name and strips a port and a
// trailing dot. It returns "" for a name that is not a plausible host.
func normalizeHost(raw string) string {
	host := strings.ToLower(raw)
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > MaxHostLength || !strings.Contains(host, ".") || strings.ContainsAny(host, "*/\\ \x00[]") {
		return ""
	}
	return host
}

// Authorized reports whether the core allows host now, reusing a recent
// decision. A failed lookup is a refusal for the caller, not cached.
func (m *Manager) Authorized(ctx context.Context, host string) bool {
	host = normalizeHost(host)
	if host == "" {
		return false
	}
	now := m.clock.Now()
	m.mu.Lock()
	entry, ok := m.decisions[host]
	m.mu.Unlock()
	if ok && now.Before(entry.until) {
		return entry.allowed
	}
	decision, err := m.core.Authorize(ctx, host)
	if err != nil {
		m.log.WarnContext(ctx, "certificate decision unavailable", "error", err)
		return false
	}
	ttl := m.cfg.RefuseTTL
	if decision.Allowed {
		ttl = m.cfg.AllowTTL
	}
	m.mu.Lock()
	m.decisions[host] = decisionEntry{allowed: decision.Allowed, until: now.Add(ttl)}
	if !decision.Allowed {
		delete(m.certs, host) // a refused host stops being served at once
	}
	m.mu.Unlock()
	return decision.Allowed
}

// GetCertificate is the tls.Config callback. It serves only hosts the core
// allows, from the cache or the core, and orders one on demand when the core
// holds none. A refused or unknown host gets no certificate (the handshake
// fails).
func (m *Manager) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	ctx := hello.Context()
	if ctx == nil { // a hand-built ClientHelloInfo has none
		ctx = context.Background()
	}
	host := normalizeHost(hello.ServerName)
	if host == "" || !m.Authorized(ctx, host) {
		m.met.handshake(ctx, "refused")
		return nil, errors.New("edgecert: no certificate for this name")
	}
	cert, err := m.certificate(ctx, host)
	if err != nil {
		m.met.handshake(ctx, "error")
		return nil, err
	}
	m.met.handshake(ctx, "served")
	return cert, nil
}

// certificate returns the host's certificate from the cache, refreshing it
// from the core when due, and ordering one when the core has none.
func (m *Manager) certificate(ctx context.Context, host string) (*tls.Certificate, error) {
	now := m.clock.Now()
	m.mu.Lock()
	entry, ok := m.certs[host]
	m.mu.Unlock()
	if ok && now.Before(entry.refreshAt) && now.Before(entry.notAfter) {
		return entry.cert, nil
	}
	cert, err := m.load(ctx, host)
	switch {
	case err == nil:
		return cert, nil
	case !errors.Is(err, ErrNoCertificate):
		if ok && now.Before(entry.notAfter) {
			return entry.cert, nil // the core is unreachable: keep serving what we have
		}
		return nil, fmt.Errorf("edgecert: %w", err)
	}
	return m.orderOnDemand(ctx, host)
}

// load reads the host's certificate from the core into the cache.
func (m *Manager) load(ctx context.Context, host string) (*tls.Certificate, error) {
	bundle, err := m.core.Get(ctx, host)
	if err != nil {
		if errors.Is(err, ErrNoCertificate) {
			m.mu.Lock()
			delete(m.certs, host)
			m.mu.Unlock()
		}
		return nil, err //nolint:wrapcheck // callers match ErrNoCertificate
	}
	pair, err := tls.X509KeyPair([]byte(bundle.ChainPEM), []byte(bundle.KeyPEM))
	if err != nil {
		return nil, errors.New("edgecert: the stored certificate does not parse")
	}
	m.mu.Lock()
	m.certs[host] = certEntry{cert: &pair, notAfter: bundle.NotAfter, refreshAt: m.clock.Now().Add(m.cfg.RefreshInterval)}
	m.mu.Unlock()
	return &pair, nil
}

// orderOnDemand orders a certificate for a handshake, one order per host
// at a time in this replica (the core's lease keeps the other replicas out).
func (m *Manager) orderOnDemand(ctx context.Context, host string) (*tls.Certificate, error) {
	value, err, _ := m.flight.Do(host, func() (any, error) {
		orderCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.cfg.OnDemandTimeout)
		defer cancel()
		if err := m.Order(orderCtx, host, "issue"); err != nil {
			return nil, err
		}
		return m.load(orderCtx, host)
	})
	if err != nil {
		return nil, fmt.Errorf("edgecert: no certificate yet: %w", err)
	}
	cert, _ := value.(*tls.Certificate) //nolint:errcheck // a failed assertion yields nil, handled below
	return cert, nil
}

// Order runs one order of host through the core's lease: begin, obtain,
// complete or fail. kind ("issue" or "renew") only labels the metrics. A
// host the core does not grant (held lease, backoff, rate limit, not
// needed) is not an error; a failed order is reported to the core and
// returned.
func (m *Manager) Order(ctx context.Context, host, kind string) error {
	grant, err := m.core.Begin(ctx, host)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if grant.Outcome != OutcomeGranted {
		// Another replica holds the lease, the host is in backoff or rate
		// limited, needs nothing, or is no longer authorized: nothing to do.
		m.met.order(ctx, kind, "skipped", string(grant.Outcome))
		return nil
	}
	bundle, err := m.issuer.Obtain(ctx, host)
	if err != nil {
		class := FailureOther
		if issueErr := (*IssueError)(nil); errors.As(err, &issueErr) {
			class = issueErr.Class
		}
		m.met.order(ctx, kind, "failed", string(class))
		if class == FailureACMERateLimited {
			m.met.rateLimited(ctx)
		}
		// The failure is reported on a context that outlives the order's.
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if failErr := m.core.Fail(reportCtx, host, grant.LeaseID, class); failErr != nil {
			m.log.WarnContext(ctx, "reporting a failed certificate order failed", "error", failErr)
		}
		m.log.WarnContext(ctx, "certificate order failed", "kind", kind, "class", string(class))
		return fmt.Errorf("obtain: %w", err)
	}
	if err := m.core.Complete(ctx, host, grant.LeaseID, bundle); err != nil {
		m.met.order(ctx, kind, "failed", "store_refused")
		return fmt.Errorf("complete: %w", err)
	}
	m.met.order(ctx, kind, "issued", "none")
	return nil
}

// Reconcile runs one pass over the core's work list: it orders every host
// that has no certificate or is inside the renewal window, and records how
// many of the listed certificates expire within ExpiryWarning. It returns the
// first order error after trying every host.
func (m *Manager) Reconcile(ctx context.Context) error {
	work, err := m.core.Work(ctx, m.cfg.WorkLimit)
	if err != nil {
		return fmt.Errorf("edgecert: work list: %w", err)
	}
	now := m.clock.Now()
	var first error
	var expiring int64
	for _, item := range work {
		kind := "issue"
		if !item.NotAfter.IsZero() {
			kind = "renew"
			if item.NotAfter.Before(now.Add(ExpiryWarning)) {
				expiring++
			}
		}
		if err := m.Order(ctx, item.Host, kind); err != nil && first == nil {
			first = err
		}
	}
	m.expiring.Store(expiring)
	return first
}

// Run reconciles every ReconcileEvery until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.ReconcileEvery)
	defer ticker.Stop()
	for {
		if err := m.Reconcile(ctx); err != nil && ctx.Err() == nil {
			m.log.WarnContext(ctx, "certificate reconcile", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type metrics struct {
	orders        metric.Int64Counter
	rateLimitHits metric.Int64Counter
	handshakes    metric.Int64Counter
}

func newMetrics(meter metric.Meter, expiring *atomic.Int64) (*metrics, error) {
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("edgecert")
	}
	orders, err := meter.Int64Counter("concord_edge_certificate_orders_total",
		metric.WithDescription("Certificate orders by kind (issue, renew), outcome (issued, failed, skipped) and reason."))
	if err != nil {
		return nil, fmt.Errorf("edgecert: metrics: %w", err)
	}
	limited, err := meter.Int64Counter("concord_edge_acme_rate_limited_total",
		metric.WithDescription("Orders the ACME server answered with a rate limit."))
	if err != nil {
		return nil, fmt.Errorf("edgecert: metrics: %w", err)
	}
	handshakes, err := meter.Int64Counter("concord_edge_certificate_handshakes_total",
		metric.WithDescription("TLS handshakes for customer hosts by result (served, refused, error)."))
	if err != nil {
		return nil, fmt.Errorf("edgecert: metrics: %w", err)
	}
	if _, err := meter.Int64ObservableGauge("concord_edge_certificates_expiring_soon",
		metric.WithDescription("Certificates in the work list that expire within 14 days: renewal has failed for weeks."),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(expiring.Load())
			return nil
		})); err != nil {
		return nil, fmt.Errorf("edgecert: metrics: %w", err)
	}
	return &metrics{orders: orders, rateLimitHits: limited, handshakes: handshakes}, nil
}

func (m *metrics) order(ctx context.Context, kind, outcome, why string) {
	m.orders.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", kind), attribute.String("outcome", outcome), attribute.String("reason", why)))
}

func (m *metrics) rateLimited(ctx context.Context) { m.rateLimitHits.Add(ctx, 1) }

func (m *metrics) handshake(ctx context.Context, result string) {
	m.handshakes.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}
