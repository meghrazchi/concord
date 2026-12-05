// Package app is the Mail Core composition root (architecture skill): it reads
// configuration, selects a driver for every port by name, and wires them into
// the concord-core binary. No other package chooses drivers, and nothing is
// registered through init() side effects.
//
// Driver selection (see docs/DEVELOPMENT.md for every variable):
//
//	CONCORD_STORE_DRIVER     memory (default) | postgres (not yet available)
//	CONCORD_DISPATCH_DRIVER  unset (disabled) | inline, nats (not yet available)
//	CONCORD_KEYS_DRIVER      unset (disabled) | local, openbao (not yet available)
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

	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// ServiceName is the default CONCORD_SERVICE_NAME of the Mail Core.
const ServiceName = "concord-core"

// Known driver names. Names listed here but not handled by a build function
// are reserved for drivers that are planned but not implemented yet.
var (
	storeDrivers    = []string{memory.Name, "postgres"}
	dispatchDrivers = []string{"inline", "nats"}
	keysDrivers     = []string{"local", "openbao"}
)

// Config is the Mail Core configuration.
type Config struct {
	config.Base

	// StoreDriver selects the store ports' driver (CONCORD_STORE_DRIVER).
	StoreDriver string `env:"STORE_DRIVER" envDefault:"memory"`
	// DispatchDriver selects the Dispatcher (CONCORD_DISPATCH_DRIVER); empty
	// disables dispatch.
	DispatchDriver string `env:"DISPATCH_DRIVER"`
	// KeysDriver selects the KeyManager (CONCORD_KEYS_DRIVER); empty disables
	// envelope encryption.
	KeysDriver string `env:"KEYS_DRIVER"`
}

// Validate checks driver names and environment rules.
func (c *Config) Validate() error {
	var errs []error
	if !slices.Contains(storeDrivers, c.StoreDriver) {
		errs = append(errs, config.Invalid("STORE_DRIVER", "must be one of "+strings.Join(storeDrivers, ", ")))
	}
	if c.StoreDriver == memory.Name && c.Env == config.EnvProd {
		errs = append(errs, config.Invalid("STORE_DRIVER", "memory is not allowed when CONCORD_ENV=prod"))
	}
	if c.DispatchDriver != "" && !slices.Contains(dispatchDrivers, c.DispatchDriver) {
		errs = append(errs, config.Invalid("DISPATCH_DRIVER", "must be empty or one of "+strings.Join(dispatchDrivers, ", ")))
	}
	if c.KeysDriver != "" && !slices.Contains(keysDrivers, c.KeysDriver) {
		errs = append(errs, config.Invalid("KEYS_DRIVER", "must be empty or one of "+strings.Join(keysDrivers, ", ")))
	}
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
	// Dispatcher is nil when dispatch is disabled.
	Dispatcher ports.Dispatcher
	// Keys is nil when envelope encryption is disabled.
	Keys ports.KeyManager
	// Close releases driver resources (pools, connections).
	Close func(ctx context.Context) error
}

// Build constructs every driver selected by cfg.
func Build(ctx context.Context, cfg Config) (Drivers, error) {
	d := Drivers{Close: func(context.Context) error { return nil }}
	stores, tx, pinger, err := buildStores(ctx, cfg.StoreDriver)
	if err != nil {
		return Drivers{}, err
	}
	d.Stores, d.Tx, d.StorePinger = stores, tx, pinger
	// No dispatcher or key manager driver exists yet: an empty name disables
	// the port and every known name reports ErrDriverUnavailable.
	if err := checkPlanned("CONCORD_DISPATCH_DRIVER", cfg.DispatchDriver, dispatchDrivers); err != nil {
		return Drivers{}, err
	}
	if err := checkPlanned("CONCORD_KEYS_DRIVER", cfg.KeysDriver, keysDrivers); err != nil {
		return Drivers{}, err
	}
	return d, nil
}

func buildStores(_ context.Context, name string) (ports.Stores, ports.Transactor, ports.Pinger, error) {
	switch name {
	case memory.Name:
		s := memory.New()
		stores := s.Stores()
		return stores, s, s, nil
	case "postgres":
		return ports.Stores{}, nil, nil, fmt.Errorf("CONCORD_STORE_DRIVER=%s: %w", name, ErrDriverUnavailable)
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
			"store_driver", cfg.StoreDriver, "dispatch_driver", cfg.DispatchDriver, "keys_driver", cfg.KeysDriver)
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
