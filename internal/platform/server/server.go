// Package server builds hardened HTTP servers and runs them with the graceful
// shutdown contract of docs/DEPLOYMENT.md §4:
//
//  1. On SIGTERM/SIGINT (or parent context cancellation) readiness turns
//     false immediately (/readyz returns 503).
//  2. Wait DrainDelay (default 5 s) so load balancers stop routing to the pod.
//  3. Stop accepting connections and drain in-flight requests (http.Server
//     Shutdown) within the ShutdownTimeout budget (default 30 s).
//  4. Run the shutdown hooks (flush telemetry, close pools) with what is left
//     of the budget.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Config holds the timeouts and limits applied to every server.
type Config struct {
	// ReadHeaderTimeout bounds reading request headers (slowloris defense).
	ReadHeaderTimeout time.Duration
	// ReadTimeout bounds reading the whole request, body included.
	ReadTimeout time.Duration
	// WriteTimeout bounds writing the response.
	WriteTimeout time.Duration
	// IdleTimeout bounds keep-alive idle time.
	IdleTimeout time.Duration
	// MaxHeaderBytes caps the request header size.
	MaxHeaderBytes int
}

// DefaultConfig returns conservative limits for API and admin servers.
func DefaultConfig() Config {
	return Config{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

// New returns an http.Server for addr serving h with cfg's limits. Zero fields
// in cfg take the DefaultConfig value. The server speaks HTTP/1.1 and
// unencrypted HTTP/2 (h2c), which Connect clients use inside the mesh (TLS is
// terminated by the ambient mesh, ADR-022).
func New(addr string, handler http.Handler, cfg Config) *http.Server {
	def := DefaultConfig()
	if cfg.ReadHeaderTimeout <= 0 {
		cfg.ReadHeaderTimeout = def.ReadHeaderTimeout
	}
	if cfg.ReadTimeout <= 0 {
		cfg.ReadTimeout = def.ReadTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = def.WriteTimeout
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = def.IdleTimeout
	}
	if cfg.MaxHeaderBytes <= 0 {
		cfg.MaxHeaderBytes = def.MaxHeaderBytes
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    cfg.MaxHeaderBytes,
		Protocols:         &protocols,
	}
}

// Hook is a shutdown step run after the servers have stopped, for example
// telemetry.Provider.Shutdown.
type Hook func(ctx context.Context) error

// Options configures Run.
type Options struct {
	// Servers are the public servers. They stop accepting connections first.
	Servers []*http.Server
	// Admin is the admin server (health, metrics). It keeps answering during
	// the drain delay so /readyz can report 503, and stops last. Optional.
	Admin *http.Server
	// StartDraining is called as soon as shutdown begins (typically
	// health.Checker.StartDraining). Optional.
	StartDraining func()
	// Hooks run in order after the servers stopped, sharing the remaining
	// shutdown budget.
	Hooks []Hook
	// DrainDelay is the wait between StartDraining and stopping listeners.
	DrainDelay time.Duration
	// ShutdownTimeout is the budget for stopping servers and running hooks;
	// zero means 30 s.
	ShutdownTimeout time.Duration
	// Signals that trigger shutdown; nil means SIGTERM and SIGINT.
	Signals []os.Signal
	// Logger receives lifecycle events; nil discards them.
	Logger *slog.Logger
	// OnListening, when set, is called once every listener is bound, with the
	// actual addresses (useful with ":0" in tests).
	OnListening func(addrs map[*http.Server]net.Addr)
}

// ErrNoServers is returned when Options has no server at all.
var ErrNoServers = errors.New("server: no servers to run")

// Run binds every server, serves until ctx is canceled, a signal arrives or a
// server fails, then performs the graceful shutdown sequence. Signals are
// only caught until shutdown begins: a second signal during the drain delay
// or the shutdown budget terminates the process (operator force-quit). It
// returns nil after a clean shutdown triggered by a signal or ctx, and the
// serve or shutdown errors otherwise.
func Run(ctx context.Context, opts Options) error {
	all := append([]*http.Server(nil), opts.Servers...)
	if opts.Admin != nil {
		all = append(all, opts.Admin)
	}
	if len(all) == 0 {
		return ErrNoServers
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	signals := opts.Signals
	if signals == nil {
		signals = []os.Signal{syscall.SIGTERM, os.Interrupt}
	}
	sigCtx, stop := signal.NotifyContext(ctx, signals...)
	defer stop()

	listeners, err := listen(sigCtx, all)
	if err != nil {
		return err
	}
	if opts.OnListening != nil {
		addrs := make(map[*http.Server]net.Addr, len(all))
		for i, s := range all {
			addrs[s] = listeners[i].Addr()
		}
		opts.OnListening(addrs)
	}

	serveErr := make(chan error, len(all))
	for i, s := range all {
		log.InfoContext(ctx, "server listening", "addr", listeners[i].Addr().String())
		go func() {
			if err := s.Serve(listeners[i]); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("server %s: %w", listeners[i].Addr(), err)
			}
		}()
	}

	var runErr error
	select {
	case <-sigCtx.Done():
		log.InfoContext(ctx, "shutdown requested")
	case runErr = <-serveErr:
		log.ErrorContext(ctx, "server failed, shutting down", "error", runErr)
	}
	// Stop catching signals before draining, so that a second SIGINT or
	// SIGTERM gets the default behavior and terminates a stuck shutdown.
	stop()
	return errors.Join(runErr, shutdown(ctx, opts, log))
}

func listen(ctx context.Context, servers []*http.Server) ([]net.Listener, error) {
	var lc net.ListenConfig
	listeners := make([]net.Listener, 0, len(servers))
	for _, s := range servers {
		l, err := lc.Listen(ctx, "tcp", s.Addr)
		if err != nil {
			err = fmt.Errorf("server: listen %s: %w", s.Addr, err)
			for _, open := range listeners {
				err = errors.Join(err, open.Close())
			}
			return nil, err
		}
		listeners = append(listeners, l)
	}
	return listeners, nil
}

func shutdown(parent context.Context, opts Options, log *slog.Logger) error {
	// The parent may already be canceled; shutdown must still get its budget.
	base := context.WithoutCancel(parent)
	if opts.StartDraining != nil {
		opts.StartDraining()
	}
	if opts.DrainDelay > 0 {
		log.InfoContext(base, "draining", "delay", opts.DrainDelay.String())
		t := time.NewTimer(opts.DrainDelay)
		<-t.C
	}
	budget := opts.ShutdownTimeout
	if budget <= 0 {
		budget = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(base, budget)
	defer cancel()

	var errs []error
	for _, s := range opts.Servers {
		if err := s.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("server: shutdown %s: %w", s.Addr, err))
		}
	}
	for _, h := range opts.Hooks {
		if err := h(ctx); err != nil {
			errs = append(errs, fmt.Errorf("server: shutdown hook: %w", err))
		}
	}
	if opts.Admin != nil {
		if err := opts.Admin.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("server: shutdown admin: %w", err))
		}
	}
	if len(errs) > 0 {
		log.ErrorContext(base, "shutdown finished with errors", "error", errors.Join(errs...))
		return errors.Join(errs...)
	}
	log.InfoContext(base, "shutdown complete")
	return nil
}
