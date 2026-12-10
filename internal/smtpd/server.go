package smtpd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-smtp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Defaults of docs/SMTP.md §5.
const (
	DefaultMaxMessageBytes    = 25 << 20
	DefaultMaxRecipients      = 50
	DefaultMaxConnections     = 1000
	DefaultMaxConnsPerIP      = 20
	DefaultMaxConnsPerKey     = 20
	DefaultMaxPreAuthCommands = 20
	DefaultAuthDeadline       = 60 * time.Second
	DefaultMaxLineLength      = 2000
	DefaultMaxMessagesPerConn = 100
	DefaultIdleTimeout        = 60 * time.Second
	DefaultDataTimeout        = 5 * time.Minute
	DefaultWriteTimeout       = 60 * time.Second
	DefaultAuthTimeout        = 10 * time.Second
	DefaultSubmitTimeout      = 30 * time.Minute
)

// Options configures a Server. Zero values take the defaults above.
type Options struct {
	// Hostname is announced in the greeting and EHLO reply.
	Hostname string
	// SubmissionAddr is the STARTTLS listener (":587"); empty disables it.
	SubmissionAddr string
	// SMTPSAddr is the implicit-TLS listener (":465"); empty disables it.
	SMTPSAddr string
	// TLSConfig serves both listeners; required.
	TLSConfig *tls.Config
	// Credentials authenticates AUTH keys (CredentialService); required.
	Credentials CredentialAuthenticator
	// Messages receives DATA (MessageService.SubmitMessage); required.
	Messages MessageSubmitter
	// Lockout limits failed AUTH per client IP; nil builds the default
	// (5 failures in 15 minutes) on Clock.
	Lockout *Lockout
	// Clock is used for durations and the default lockout; nil means real.
	Clock clock.Clock
	// Logger receives operational events; nil discards them.
	Logger *slog.Logger
	// Meter records metrics; nil disables them.
	Meter metric.Meter
	// Tracer records the smtp.DATA span; nil disables tracing.
	Tracer trace.Tracer
	// Relay enables the in-cluster mailbox relay listener (relay.go); nil
	// disables it. It shares the size, recipient, line and timeout limits
	// below, but has its own connection budget.
	Relay *RelayOptions

	// MaxMessageBytes is advertised in SIZE and enforced while reading DATA.
	MaxMessageBytes int64
	// MaxRecipients caps RCPT commands per message.
	MaxRecipients int
	// MaxConnections caps open connections across both listeners. A
	// connection over the cap is answered 421 and closed.
	MaxConnections int
	// MaxConnsPerIP caps open connections from one client IP (421 above it).
	// The client IP is the TCP peer, or the source of the PROXY header of a
	// peer in ProxyTrustedCIDRs. Behind a load balancer that neither keeps
	// source addresses nor sends PROXY, every client shares this limit and
	// the AUTH lockout.
	MaxConnsPerIP int
	// MaxConnsPerKey caps authenticated connections per credential (454 on
	// AUTH above it).
	MaxConnsPerKey int
	// ProxyTrustedCIDRs are the load balancer addresses that must open every
	// connection with a PROXY protocol v1 or v2 header (see proxy.go); empty
	// disables the PROXY protocol. Peers outside them are never parsed.
	ProxyTrustedCIDRs []netip.Prefix
	// ProxyHeaderTimeout bounds the wait for the PROXY header.
	ProxyHeaderTimeout time.Duration
	// MaxPreAuthCommands caps the commands read before AUTH succeeds; the
	// connection is then closed with 421.
	MaxPreAuthCommands int
	// AuthDeadline bounds the time from accept to a successful AUTH; the
	// connection is then closed with 421.
	AuthDeadline time.Duration
	// MaxLineLength caps command and DATA line length.
	MaxLineLength int
	// MaxMessagesPerConn caps transactions per connection.
	MaxMessagesPerConn int
	// IdleTimeout bounds the wait for the next command.
	IdleTimeout time.Duration
	// DataTimeout bounds each read during DATA (it slides with progress).
	DataTimeout time.Duration
	// WriteTimeout bounds each reply write.
	WriteTimeout time.Duration
	// AuthTimeout bounds the core Authenticate call.
	AuthTimeout time.Duration
	// SubmitTimeout bounds a whole DATA or BDAT transfer and its
	// SubmitMessage call.
	SubmitTimeout time.Duration
}

// Server is the submission server. Build it with New, start it with Start
// and stop it with Shutdown.
type Server struct {
	opts     Options
	creds    CredentialAuthenticator
	messages MessageSubmitter
	lockout  *Lockout
	clock    clock.Clock
	log      *slog.Logger
	tracer   trace.Tracer
	metrics  *metrics
	tracker  *connTracker
	proxy    proxySettings
	relay    *RelayOptions
	// relayTracker bounds the relay connections apart from the public ones;
	// nil without a relay. relayTLS is the relay listener configuration.
	relayTracker *connTracker
	relayTLS     *tls.Config
	keyConns     *connCounts
	data         *activity
	bufs         sync.Pool

	// baseCtx parents every core call; cancelCalls ends them on a forced
	// shutdown.
	baseCtx     context.Context //nolint:containedctx // server lifetime, canceled by Shutdown
	cancelCalls context.CancelFunc

	servers   []*smtp.Server
	listeners []net.Listener

	mu      sync.Mutex
	addrs   map[string]net.Addr
	started bool
	wg      sync.WaitGroup
}

// Listener names used by Addr.
const (
	ListenerSubmission = "submission"
	ListenerSMTPS      = "smtps"
	ListenerRelay      = "relay"
)

// ErrConfig is matched by every option error from New.
var ErrConfig = errors.New("smtpd: invalid options")

// New validates opts and returns a server that is not listening yet.
func New(opts Options) (*Server, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	server := &Server{
		opts: opts, creds: opts.Credentials, messages: opts.Messages, lockout: opts.Lockout,
		clock: opts.Clock, log: opts.Logger, tracer: opts.Tracer, metrics: newMetrics(opts.Meter),
		keyConns: newConnCounts(opts.MaxConnsPerKey), data: newActivity(),
		addrs: map[string]net.Addr{},
	}
	server.baseCtx, server.cancelCalls = context.WithCancel(context.Background())
	server.tracker = newConnTracker(trackerLimits{
		maxConns:           opts.MaxConnections,
		maxPerIP:           opts.MaxConnsPerIP,
		authDeadline:       opts.AuthDeadline,
		maxPreAuthCommands: int64(opts.MaxPreAuthCommands),
	}, server.metrics.session, server.metrics.rejected)
	if opts.Relay != nil {
		server.relay = opts.Relay
		server.relayTracker = newConnTracker(trackerLimits{
			maxConns:           opts.Relay.MaxConnections,
			maxPerIP:           opts.Relay.MaxConnections, // few known clients: only the total is capped
			authDeadline:       opts.AuthDeadline,
			maxPreAuthCommands: int64(opts.MaxPreAuthCommands),
		}, server.metrics.session, server.metrics.rejected)
		server.relayTLS = opts.Relay.Clients.tlsConfig(opts.Relay.Certificate, server.metrics.relayConnection)
	}
	// Up to MaxConnections headers may be pending at once.
	server.proxy = proxySettings{
		trust: proxyTrust(opts.ProxyTrustedCIDRs), timeout: opts.ProxyHeaderTimeout,
		maxPending: opts.MaxConnections, result: server.proxyResult,
	}
	return server, nil
}

func (o *Options) normalize() error {
	var errs []error
	if o.Hostname == "" || strings.ContainsAny(o.Hostname, " \t\r\n") {
		errs = append(errs, errors.New("hostname must be a non-empty name without whitespace"))
	}
	if o.SubmissionAddr == "" && o.SMTPSAddr == "" {
		errs = append(errs, errors.New("at least one listener address is required"))
	}
	if o.TLSConfig == nil {
		errs = append(errs, errors.New("TLS configuration is required"))
	}
	if o.Credentials == nil || o.Messages == nil {
		errs = append(errs, errors.New("core clients are required"))
	}
	errs = append(errs, o.validateOptionalListeners()...)
	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", ErrConfig, errors.Join(errs...))
	}
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Tracer == nil {
		o.Tracer = tracenoop.NewTracerProvider().Tracer("smtpd")
	}
	if o.Lockout == nil {
		o.Lockout = NewLockout(o.Clock, 0, 0, 0)
	}
	if o.Relay != nil {
		setDefault(&o.Relay.MaxConnections, DefaultRelayMaxConnections)
	}
	o.setLimitDefaults()
	return nil
}

func (o *Options) setLimitDefaults() {
	setDefault(&o.MaxMessageBytes, DefaultMaxMessageBytes)
	setDefault(&o.MaxRecipients, DefaultMaxRecipients)
	setDefault(&o.MaxConnections, DefaultMaxConnections)
	setDefault(&o.MaxConnsPerIP, DefaultMaxConnsPerIP)
	setDefault(&o.MaxConnsPerKey, DefaultMaxConnsPerKey)
	setDefault(&o.MaxPreAuthCommands, DefaultMaxPreAuthCommands)
	setDefault(&o.AuthDeadline, DefaultAuthDeadline)
	setDefault(&o.MaxLineLength, DefaultMaxLineLength)
	setDefault(&o.MaxMessagesPerConn, DefaultMaxMessagesPerConn)
	setDefault(&o.IdleTimeout, DefaultIdleTimeout)
	setDefault(&o.DataTimeout, DefaultDataTimeout)
	setDefault(&o.WriteTimeout, DefaultWriteTimeout)
	setDefault(&o.AuthTimeout, DefaultAuthTimeout)
	setDefault(&o.SubmitTimeout, DefaultSubmitTimeout)
	setDefault(&o.ProxyHeaderTimeout, DefaultProxyHeaderTimeout)
}

// validateOptionalListeners checks the settings of the relay listener and the
// PROXY protocol, which are off unless configured.
func (o *Options) validateOptionalListeners() []error {
	var errs []error
	if o.Relay != nil {
		if err := o.Relay.validate(); err != nil {
			errs = append(errs, err)
		}
	}
	if !validProxyPrefixes(o.ProxyTrustedCIDRs) {
		errs = append(errs, errors.New("proxy trusted CIDRs must be valid, masked, unmapped and narrower than /0"))
	}
	return errs
}

// validProxyPrefixes reports whether every prefix is one ParseTrustedCIDRs
// could have returned.
func validProxyPrefixes(prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if !p.IsValid() || p.Bits() == 0 || p != p.Masked() || p.Addr().Is4In6() {
			return false
		}
	}
	return true
}

func setDefault[T int | int64 | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

func (s *Server) newSMTPServer(relay bool) *smtp.Server {
	srv := smtp.NewServer(backend{srv: s, relay: relay})
	srv.Domain = s.opts.Hostname
	if !relay {
		// The relay is implicit TLS only: it never offers STARTTLS.
		srv.TLSConfig = s.opts.TLSConfig
	}
	srv.MaxMessageBytes = s.opts.MaxMessageBytes
	srv.MaxRecipients = s.opts.MaxRecipients
	srv.MaxLineLength = s.opts.MaxLineLength
	srv.ReadTimeout = s.opts.IdleTimeout
	srv.WriteTimeout = s.opts.WriteTimeout
	// AUTH is gated per session: mechanisms are only offered, and AUTH only
	// accepted, on a TLS connection (session.AuthMechanisms and Auth), which
	// lets the server answer 530 5.7.0 as docs/SMTP.md §4 specifies.
	srv.AllowInsecureAuth = true
	srv.ErrorLog = errorLog{log: s.log}
	return srv
}

// Start binds the configured listeners and serves them in the background.
// It returns once every listener is bound; Addr reports the bound addresses.
func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("smtpd: already started")
	}
	type bind struct {
		name, addr string
		tls        *tls.Config
		tracker    *connTracker
		proxy      proxySettings
		relay      bool
	}
	binds := []bind{
		{ListenerSubmission, s.opts.SubmissionAddr, nil, s.tracker, s.proxy, false},
		{ListenerSMTPS, s.opts.SMTPSAddr, s.opts.TLSConfig, s.tracker, s.proxy, false},
	}
	if s.relay != nil {
		// No PROXY protocol: the relay is reached inside the cluster only.
		binds = append(binds, bind{ListenerRelay, s.relay.Addr, s.relayTLS, s.relayTracker, proxySettings{}, true})
	}
	var relayFlags []bool
	listeners := make([]net.Listener, 0, len(binds))
	for _, binding := range binds {
		if binding.addr == "" {
			continue
		}
		l, err := binding.tracker.listen(ctx, binding.addr, binding.tls, binding.proxy)
		if err != nil {
			for _, open := range listeners {
				err = errors.Join(err, open.Close())
			}
			return fmt.Errorf("smtpd: listen %s %s: %w", binding.name, binding.addr, err)
		}
		listeners = append(listeners, l)
		relayFlags = append(relayFlags, binding.relay)
		s.addrs[binding.name] = l.Addr()
	}
	s.started = true
	s.listeners = listeners
	for i, l := range listeners {
		srv := s.newSMTPServer(relayFlags[i])
		s.servers = append(s.servers, srv)
		s.wg.Go(func() {
			if err := srv.Serve(l); err != nil && !s.tracker.draining.Load() {
				s.log.ErrorContext(context.WithoutCancel(ctx), "smtp listener failed", "error", err)
			}
		})
		s.log.InfoContext(ctx, "smtp listening", "addr", l.Addr().String())
	}
	return nil
}

// proxyResult records the outcome of one PROXY header.
func (s *Server) proxyResult(result string) {
	s.metrics.proxyHeader(result)
	switch result {
	case proxyResultProxied, proxyResultLocal:
	default:
		// No address: the peer is the load balancer.
		s.log.Debug("smtp proxy header rejected", "result", result)
	}
}

// Addr returns the bound address of a listener (ListenerSubmission,
// ListenerSMTPS or ListenerRelay), or nil.
func (s *Server) Addr(name string) net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addrs[name]
}

// Ready reports whether the server accepts connections: started and not
// draining. Register it as a readiness check.
func (s *Server) Ready(context.Context) error {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	switch {
	case !started:
		return errors.New("smtpd: not started")
	case s.tracker.draining.Load():
		return errors.New("smtpd: draining")
	default:
		return nil
	}
}

// forcedDataWait bounds the wait for DATA transfers after a forced shutdown
// has canceled their core calls and closed their connections.
const forcedDataWait = 5 * time.Second

// Shutdown stops accepting connections and drains open sessions: idle ones
// are answered 421 and closed at their next command, while a DATA or BDAT
// transfer in progress is allowed to finish. When ctx ends first, core calls
// are canceled, the remaining connections are closed and ctx's error is
// returned.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	servers, listeners := s.servers, s.listeners
	s.mu.Unlock()
	s.tracker.drain()
	if s.relayTracker != nil {
		s.relayTracker.drain()
	}
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Go(func() { errs[i] = srv.Shutdown(ctx) })
	}
	// go-smtp only closes listeners its Serve loop has registered; a loop
	// that has not started yet would otherwise accept forever.
	for _, l := range listeners {
		_ = l.Close() //nolint:gosec // already closed by go-smtp in the common case
	}
	wg.Wait()
	var out []error
	for _, err := range errs {
		if err != nil && !errors.Is(err, smtp.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			out = append(out, err)
		}
	}
	if len(out) == 0 {
		// BDAT transfers run on goroutines of their own that go-smtp does
		// not wait for.
		if err := s.data.wait(ctx); err != nil {
			out = append(out, err)
		}
	}
	if len(out) > 0 {
		s.cancelCalls()
		s.tracker.closeAll()
		if s.relayTracker != nil {
			s.relayTracker.closeAll()
		}
	}
	s.wg.Wait()
	if len(out) > 0 {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forcedDataWait)
		defer cancel()
		_ = s.data.wait(wctx) //nolint:errcheck,gosec // best effort: ctx's error is returned below
		return fmt.Errorf("smtpd: shutdown: %w", errors.Join(out...))
	}
	s.cancelCalls()
	return nil
}

// errorLog adapts go-smtp's logger. Its messages embed client addresses and
// raw errors, so only a static event is logged.
type errorLog struct{ log *slog.Logger }

func (l errorLog) Printf(format string, _ ...any) { l.event(format) }

func (l errorLog) Println(v ...any) {
	if len(v) > 0 {
		if s, ok := v[0].(string); ok {
			l.event(s)
			return
		}
	}
	l.event("")
}

func (l errorLog) event(format string) {
	if strings.HasPrefix(format, "panic") {
		l.log.Error("smtp session panic")
		return
	}
	l.log.Debug("smtp connection error")
}
