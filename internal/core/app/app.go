// Package app is the Mail Core composition root (architecture skill): it reads
// configuration, selects a driver for every port by name, and wires them into
// the concord-core binary. No other package chooses drivers, and nothing is
// registered through init() side effects.
//
// Driver selection (see docs/DEVELOPMENT.md for every variable):
//
//	CONCORD_STORE_DRIVER      memory (default) | postgres
//	CONCORD_RATELIMIT_DRIVER  memory (default) | valkey (not yet available)
//	CONCORD_DISPATCH_DRIVER   unset (disabled) | inline, nats (not yet available)
//	CONCORD_KEYS_DRIVER       unset (disabled) | memory | local, openbao (not yet available)
//	CONCORD_BLOB_DRIVER       memory (default) | postgres | s3 (not yet available)
//
// The postgres drivers share one connection pool configured by
// CONCORD_DATABASE_URL and CONCORD_DATABASE_*; the schema is applied
// separately by "concord-core migrate" as concord_migrator.
//
// memory drivers are for tests and local development and are rejected when
// CONCORD_ENV=prod.
//
// Adding a driver: implement the port, pass its contract suite in
// ports/porttest, add one case to the matching build function below, and
// document its variables.
package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	blobpg "github.com/meghrazchi/concord/internal/core/blob/postgres"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the Mail Core.
const ServiceName = "concord-core"

// Known driver names. Names listed here but not handled by a build function
// are reserved for drivers that are planned but not implemented yet.
var (
	storeDrivers     = []string{memory.Name, storepg.Name}
	rateLimitDrivers = []string{ratememory.Name, "valkey"}
	dispatchDrivers  = []string{"inline", "nats"}
	keysDrivers      = []string{keysmemory.Name, "local", "openbao"}
	blobDrivers      = []string{blobmemory.Name, blobpg.Name, "s3"}
)

// Config is the Mail Core configuration.
type Config struct {
	config.Base

	// StoreDriver selects the store ports' driver (CONCORD_STORE_DRIVER).
	StoreDriver string `env:"STORE_DRIVER" envDefault:"memory"`
	// RateLimitDriver selects the RateLimiter (CONCORD_RATELIMIT_DRIVER).
	RateLimitDriver string `env:"RATELIMIT_DRIVER" envDefault:"memory"`
	// DispatchDriver selects the Dispatcher (CONCORD_DISPATCH_DRIVER); empty
	// disables dispatch.
	DispatchDriver string `env:"DISPATCH_DRIVER"`
	// KeysDriver selects the KeyManager (CONCORD_KEYS_DRIVER); empty disables
	// envelope encryption.
	KeysDriver string `env:"KEYS_DRIVER"`
	// BlobDriver selects the BlobStore for raw message content
	// (CONCORD_BLOB_DRIVER).
	BlobDriver string `env:"BLOB_DRIVER" envDefault:"memory"`

	// DatabaseURL is the PostgreSQL connection string of the postgres drivers
	// (CONCORD_DATABASE_URL), connecting as concord_app. Required when a
	// postgres driver is selected. Prefer a mounted password file (PGPASSFILE)
	// to a password in the URL; the URL is never logged.
	DatabaseURL string `env:"DATABASE_URL"`
	// DatabaseMaxConns bounds the connection pool (CONCORD_DATABASE_MAX_CONNS).
	DatabaseMaxConns int32 `env:"DATABASE_MAX_CONNS" envDefault:"20"`
	// DatabaseMinConns is the number of idle connections kept open
	// (CONCORD_DATABASE_MIN_CONNS).
	DatabaseMinConns int32 `env:"DATABASE_MIN_CONNS" envDefault:"0"`
	// DatabaseMaxConnLifetime recycles connections
	// (CONCORD_DATABASE_MAX_CONN_LIFETIME).
	DatabaseMaxConnLifetime time.Duration `env:"DATABASE_MAX_CONN_LIFETIME" envDefault:"30m"`
	// DatabaseMaxConnIdleTime closes idle connections
	// (CONCORD_DATABASE_MAX_CONN_IDLE_TIME).
	DatabaseMaxConnIdleTime time.Duration `env:"DATABASE_MAX_CONN_IDLE_TIME" envDefault:"5m"`
	// DatabaseStatementTimeout bounds every store statement
	// (CONCORD_DATABASE_STATEMENT_TIMEOUT).
	DatabaseStatementTimeout time.Duration `env:"DATABASE_STATEMENT_TIMEOUT" envDefault:"5s"`
	// DatabaseConnectTimeout bounds dialing (CONCORD_DATABASE_CONNECT_TIMEOUT).
	DatabaseConnectTimeout time.Duration `env:"DATABASE_CONNECT_TIMEOUT" envDefault:"5s"`
}

// maxDatabaseConns caps CONCORD_DATABASE_MAX_CONNS.
const maxDatabaseConns = 1000

// usesPostgres reports whether a postgres driver is selected.
func (c *Config) usesPostgres() bool {
	return c.StoreDriver == storepg.Name || c.BlobDriver == blobpg.Name
}

// poolConfig is the pool configuration of the postgres drivers.
func (c *Config) poolConfig() storepg.PoolConfig {
	return storepg.PoolConfig{
		URL:              c.DatabaseURL,
		MaxConns:         c.DatabaseMaxConns,
		MinConns:         c.DatabaseMinConns,
		MaxConnLifetime:  c.DatabaseMaxConnLifetime,
		MaxConnIdleTime:  c.DatabaseMaxConnIdleTime,
		StatementTimeout: c.DatabaseStatementTimeout,
		ConnectTimeout:   c.DatabaseConnectTimeout,
		ApplicationName:  c.ServiceName,
	}
}

// validateDatabase checks the CONCORD_DATABASE_* variables when a postgres
// driver is selected. Messages never include the URL (it may hold a
// password).
func (c *Config) validateDatabase() []error {
	if !c.usesPostgres() {
		return nil
	}
	var errs []error
	switch {
	case strings.TrimSpace(c.DatabaseURL) == "":
		errs = append(errs, config.Invalid("DATABASE_URL", "is required when a postgres driver is selected"))
	case c.poolConfig().Validate() != nil:
		errs = append(errs, config.Invalid("DATABASE_URL", "is not a valid PostgreSQL connection string"))
	}
	if c.DatabaseMaxConns < 1 || c.DatabaseMaxConns > maxDatabaseConns {
		errs = append(errs, config.Invalid("DATABASE_MAX_CONNS", fmt.Sprintf("must be between 1 and %d", maxDatabaseConns)))
	}
	if c.DatabaseMinConns < 0 || c.DatabaseMinConns > c.DatabaseMaxConns {
		errs = append(errs, config.Invalid("DATABASE_MIN_CONNS", "must be between 0 and CONCORD_DATABASE_MAX_CONNS"))
	}
	for _, d := range []struct {
		variable string
		value    time.Duration
	}{
		{"DATABASE_MAX_CONN_LIFETIME", c.DatabaseMaxConnLifetime},
		{"DATABASE_MAX_CONN_IDLE_TIME", c.DatabaseMaxConnIdleTime},
		{"DATABASE_STATEMENT_TIMEOUT", c.DatabaseStatementTimeout},
		{"DATABASE_CONNECT_TIMEOUT", c.DatabaseConnectTimeout},
	} {
		if d.value <= 0 {
			errs = append(errs, config.Invalid(d.variable, "must be positive"))
		}
	}
	return errs
}

// Validate checks driver names and environment rules.
func (c *Config) Validate() error {
	checks := []struct {
		variable, value string
		names           []string
		optional        bool
		prodReason      string // set when the memory driver is refused in prod
	}{
		{"STORE_DRIVER", c.StoreDriver, storeDrivers, false, ""},
		{"RATELIMIT_DRIVER", c.RateLimitDriver, rateLimitDrivers, false, " (limits would be per instance)"},
		{"DISPATCH_DRIVER", c.DispatchDriver, dispatchDrivers, true, ""},
		{"KEYS_DRIVER", c.KeysDriver, keysDrivers, true, " (keys are lost on restart)"},
		{"BLOB_DRIVER", c.BlobDriver, blobDrivers, false, " (content is lost on restart)"},
	}
	var errs []error
	for _, ch := range checks {
		switch {
		case ch.optional && ch.value == "":
			continue
		case !slices.Contains(ch.names, ch.value):
			prefix := "must be one of "
			if ch.optional {
				prefix = "must be empty or one of "
			}
			errs = append(errs, config.Invalid(ch.variable, prefix+strings.Join(ch.names, ", ")))
		case ch.value == memory.Name && c.Env == config.EnvProd:
			errs = append(errs, config.Invalid(ch.variable, "memory is not allowed when CONCORD_ENV=prod"+ch.prodReason))
		}
	}
	errs = append(errs, c.validateDatabase()...)
	return errors.Join(errs...)
}

// ErrDriverUnavailable is returned for a known driver name whose
// implementation is not part of this build yet.
var ErrDriverUnavailable = errors.New("driver not available yet")

// Drivers is the set of constructed port implementations.
type Drivers struct {
	// Stores holds every store port.
	Stores ports.Stores
	// Tx runs atomic units of work over Stores.
	Tx ports.Transactor
	// StorePinger checks the store backend for /readyz.
	StorePinger ports.Pinger
	// RateLimiter enforces quotas and rate limits.
	RateLimiter ports.RateLimiter
	// Dispatcher is nil when dispatch is disabled.
	Dispatcher ports.Dispatcher
	// Keys is nil when envelope encryption is disabled.
	Keys ports.KeyManager
	// Blobs stores raw message content.
	Blobs ports.BlobStore
	// Close releases driver resources (pools, connections).
	Close func(ctx context.Context) error
}

// Build constructs every driver selected by cfg. The postgres drivers share
// one pool, opened lazily (an unreachable server fails /readyz, not Build)
// and closed by Drivers.Close.
func Build(ctx context.Context, cfg Config) (d Drivers, err error) {
	d = Drivers{Close: func(context.Context) error { return nil }}
	var pool *pgxpool.Pool
	if cfg.usesPostgres() {
		if pool, err = storepg.OpenPool(ctx, cfg.poolConfig()); err != nil {
			return Drivers{}, fmt.Errorf("CONCORD_DATABASE_URL: %w", err)
		}
		defer func() {
			if err != nil {
				pool.Close()
			}
		}()
		d.Close = func(context.Context) error {
			pool.Close()
			return nil
		}
	}
	stores, tx, pinger, err := buildStores(ctx, cfg, pool)
	if err != nil {
		return Drivers{}, err
	}
	d.Stores, d.Tx, d.StorePinger = stores, tx, pinger
	if d.RateLimiter, err = buildRateLimiter(cfg.RateLimitDriver); err != nil {
		return Drivers{}, err
	}
	// No dispatcher driver exists yet: an empty name disables the port and
	// every known name reports ErrDriverUnavailable.
	if err := checkPlanned("CONCORD_DISPATCH_DRIVER", cfg.DispatchDriver, dispatchDrivers); err != nil {
		return Drivers{}, err
	}
	if d.Keys, err = buildKeys(cfg.KeysDriver); err != nil {
		return Drivers{}, err
	}
	if d.Blobs, err = buildBlobs(cfg.BlobDriver, pool); err != nil {
		return Drivers{}, err
	}
	return d, nil
}

func buildRateLimiter(name string) (ports.RateLimiter, error) {
	if name == ratememory.Name {
		return ratememory.New(clock.Real{}), nil
	}
	if err := checkPlanned("CONCORD_RATELIMIT_DRIVER", name, rateLimitDrivers); err != nil {
		return nil, err
	}
	return nil, errors.New("CONCORD_RATELIMIT_DRIVER: a driver is required")
}

func buildKeys(name string) (ports.KeyManager, error) {
	if name == keysmemory.Name {
		k, err := keysmemory.New(nil)
		if err != nil {
			return nil, fmt.Errorf("CONCORD_KEYS_DRIVER=%s: %w", name, err)
		}
		return k, nil
	}
	return nil, checkPlanned("CONCORD_KEYS_DRIVER", name, keysDrivers)
}

func buildBlobs(name string, pool *pgxpool.Pool) (ports.BlobStore, error) {
	switch name {
	case blobmemory.Name:
		return blobmemory.New(), nil
	case blobpg.Name:
		return blobpg.New(pool, clock.Real{}, 0), nil
	}
	if err := checkPlanned("CONCORD_BLOB_DRIVER", name, blobDrivers); err != nil {
		return nil, err
	}
	return nil, errors.New("CONCORD_BLOB_DRIVER: a driver is required")
}

func buildStores(_ context.Context, cfg Config, pool *pgxpool.Pool) (ports.Stores, ports.Transactor, ports.Pinger, error) {
	switch name := cfg.StoreDriver; name {
	case memory.Name:
		s := memory.New()
		stores := s.Stores()
		return stores, s, s, nil
	case storepg.Name:
		s := storepg.New(pool, storepg.Options{StatementTimeout: cfg.DatabaseStatementTimeout})
		stores := s.Stores()
		return stores, s, s, nil
	default:
		return ports.Stores{}, nil, nil, fmt.Errorf("CONCORD_STORE_DRIVER=%q: unknown driver", name)
	}
}

func checkPlanned(variable, name string, planned []string) error {
	switch {
	case name == "":
		return nil
	case slices.Contains(planned, name):
		return fmt.Errorf("%s=%s: %w", variable, name, ErrDriverUnavailable)
	default:
		return fmt.Errorf("%s=%q: unknown driver", variable, name)
	}
}

// Setup returns the service.Setup hook of concord-core: it builds the drivers,
// registers the store readiness check and the driver shutdown hook. The RPC
// handlers (internal/core/rpc) will be mounted on the returned mux.
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		d, err := Build(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if err := deps.Health.Register("store", d.StorePinger.Ping); err != nil {
			return nil, fmt.Errorf("app: %w", err)
		}
		deps.OnShutdown(d.Close)
		deps.Logger.InfoContext(ctx, "drivers ready",
			"store_driver", cfg.StoreDriver, "ratelimit_driver", cfg.RateLimitDriver,
			"dispatch_driver", cfg.DispatchDriver, "keys_driver", cfg.KeysDriver, "blob_driver", cfg.BlobDriver)
		return http.NewServeMux(), nil
	}
}

// Options customizes Main (tests).
type Options struct {
	// Program carries the I/O and test hooks; Name and Setup are set by Main.
	Program service.Program
}

// Main loads the Mail Core configuration and runs concord-core. It returns the
// process exit code.
func Main(ctx context.Context, opts Options) int {
	p := opts.Program
	p.Name = ServiceName
	var cfg Config
	loadOpts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": ServiceName})}
	if p.Environ != nil {
		loadOpts = append(loadOpts, config.WithEnvironment(p.Environ))
	}
	if err := config.Load(&cfg, loadOpts...); err != nil {
		return service.ReportConfigError(p, err)
	}
	return service.RunProgram(ctx, p, cfg.Base, Setup(cfg))
}
