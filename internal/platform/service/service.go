// Package service is the shared bootstrap of every Concord binary. A main
// function only names the service and, optionally, supplies a Setup hook that
// builds the public handler:
//
//	func main() { os.Exit(service.Main(context.Background(), service.Program{Name: "concord-api"})) }
//
// Run wires configuration (config.Base), the redacting JSON logger,
// OpenTelemetry, the admin server (/livez, /readyz, /metrics) and the public
// server, then follows the graceful shutdown contract of docs/DEPLOYMENT.md §4
// through server.Run.
package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/health"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/server"
	"github.com/meghrazchi/concord/internal/platform/telemetry"
	"github.com/meghrazchi/concord/internal/platform/version"
)

// Exit codes returned by Main.
const (
	ExitOK          = 0
	ExitRuntime     = 1
	ExitConfigError = 2
)

// Deps are the shared dependencies handed to Setup.
type Deps struct {
	// Config is the validated base configuration.
	Config config.Base
	// Logger is the service logger (redacting, JSON).
	Logger *slog.Logger
	// Telemetry holds the tracer and meter providers.
	Telemetry *telemetry.Provider
	// Health is where readiness checks are registered.
	Health *health.Checker
	// OnShutdown registers a hook that runs after the servers stopped and
	// before telemetry is flushed (close pools, flush queues).
	OnShutdown func(server.Hook)
}

// Setup builds the public HTTP handler. Returning a nil handler serves 404 on
// every path (adapters that are not implemented yet).
type Setup func(ctx context.Context, d Deps) (http.Handler, error)

// Options configures Run.
type Options struct {
	// Config is the loaded base configuration.
	Config config.Base
	// Logs receives JSON log lines; nil means os.Stdout.
	Logs io.Writer
	// Setup builds the public handler; optional.
	Setup Setup
	// OnListening is called with the bound public and admin addresses
	// (tests).
	OnListening func(public, admin net.Addr)
	// ServerConfig overrides the HTTP limits; zero values use defaults.
	ServerConfig server.Config
	// TrustTraceContext continues the trace of incoming requests: set by
	// internal services (concord-core) that only the mesh can reach. Public
	// services leave it false (telemetry.HTTPOptions).
	TrustTraceContext bool
}

// Run starts the service and blocks until shutdown completes. Every error it
// returns has already been logged once through the service logger, so a
// failed start always leaves its reason in the pod logs.
func Run(ctx context.Context, opts Options) error {
	cfg := opts.Config
	logs := opts.Logs
	if logs == nil {
		logs = os.Stdout
	}
	info := version.Get()
	log := logging.New(logs, logging.Options{
		Level: cfg.LogLevel, Service: cfg.ServiceName, Version: info.Version, Env: string(cfg.Env),
	})

	tel, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName:    cfg.ServiceName,
		ServiceVersion: info.Version,
		Environment:    string(cfg.Env),
		Endpoint:       cfg.OTLPEndpoint,
		Protocol:       telemetry.Protocol(cfg.OTLPProtocol),
		Insecure:       cfg.OTLPInsecure,
	})
	if err != nil {
		err = fmt.Errorf("service: telemetry: %w", err)
		log.ErrorContext(ctx, "service failed to start", "error", err)
		return err
	}
	tel.InstallGlobals()

	checker := health.New(0)
	var hooks []server.Hook
	deps := Deps{
		Config: cfg, Logger: log, Telemetry: tel, Health: checker,
		OnShutdown: func(h server.Hook) { hooks = append(hooks, h) },
	}

	var public http.Handler
	if opts.Setup != nil {
		public, err = opts.Setup(ctx, deps)
		if err != nil {
			err = errors.Join(fmt.Errorf("service: setup: %w", err), tel.Shutdown(context.WithoutCancel(ctx)))
			log.ErrorContext(ctx, "service failed to start", "error", err)
			return err
		}
	}
	if public == nil {
		public = http.NotFoundHandler()
	}
	// Every public request is measured (http.server.request.duration):
	// the request SLOs and the canary analysis read it.
	public = tel.HTTPHandler(public, telemetry.HTTPOptions{TrustTraceContext: opts.TrustTraceContext})

	adminMux := http.NewServeMux()
	checker.Mount(adminMux)
	adminMux.Handle("GET /metrics", tel.MetricsHandler())

	publicSrv := server.New(cfg.HTTPAddr, public, opts.ServerConfig)
	adminSrv := server.New(cfg.AdminAddr, adminMux, opts.ServerConfig)

	log.InfoContext(ctx, "starting", "commit", info.Commit, "go_version", info.GoVersion)
	runOpts := server.Options{
		Servers:         []*http.Server{publicSrv},
		Admin:           adminSrv,
		StartDraining:   checker.StartDraining,
		Hooks:           append(hooks, tel.Shutdown),
		DrainDelay:      cfg.ShutdownDrainDelay,
		ShutdownTimeout: cfg.ShutdownTimeout,
		Logger:          log,
	}
	if opts.OnListening != nil {
		runOpts.OnListening = func(addrs map[*http.Server]net.Addr) {
			opts.OnListening(addrs[publicSrv], addrs[adminSrv])
		}
	}
	if err := server.Run(ctx, runOpts); err != nil {
		log.ErrorContext(ctx, "service stopped with error", "error", err)
		return fmt.Errorf("service: %w", err)
	}
	return nil
}

// Program describes a binary for Main.
type Program struct {
	// Name is the default CONCORD_SERVICE_NAME, for example "concord-api".
	Name string
	// Setup builds the public handler; optional.
	Setup Setup
	// Stdout receives logs; nil means os.Stdout.
	Stdout io.Writer
	// Stderr receives configuration errors; nil means os.Stderr.
	Stderr io.Writer
	// Environ replaces the process environment when non-nil (tests).
	Environ map[string]string
	// OnListening is passed to Options (tests).
	OnListening func(public, admin net.Addr)
	// TrustTraceContext is passed to Options.
	TrustTraceContext bool
}

// Main loads the base configuration from the environment, runs the service
// and returns the process exit code.
func Main(ctx context.Context, p Program) int {
	var cfg config.Base
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})}
	if p.Environ != nil {
		opts = append(opts, config.WithEnvironment(p.Environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return ReportConfigError(p, err)
	}
	return RunProgram(ctx, p, cfg, p.Setup)
}

// ReportConfigError prints a configuration error for p and returns
// ExitConfigError. Binaries with their own configuration struct use it.
func ReportConfigError(p Program, err error) int {
	stderr := p.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	if _, werr := fmt.Fprintf(stderr, "%s: %v\n", p.Name, err); werr != nil {
		return ExitConfigError // stderr is gone; the exit code still reports the failure
	}
	return ExitConfigError
}

// RunProgram runs p with an already loaded configuration and returns the exit
// code. Binaries with their own configuration struct use it. Run has already
// logged the error behind ExitRuntime.
func RunProgram(ctx context.Context, p Program, cfg config.Base, setup Setup) int {
	err := Run(ctx, Options{
		Config: cfg, Logs: p.Stdout, Setup: setup, OnListening: p.OnListening, TrustTraceContext: p.TrustTraceContext,
	})
	if err != nil {
		return ExitRuntime
	}
	return ExitOK
}
