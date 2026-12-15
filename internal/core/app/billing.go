package app

import (
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/meghrazchi/concord/internal/billing"
	billingfile "github.com/meghrazchi/concord/internal/billing/file"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/billingexport"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// Billing drivers (CONCORD_BILLING_DRIVER). Empty turns the export off, the
// state of a self-hosted deployment without billing (ADR-027).
const (
	BillingDriverOff    = ""
	BillingDriverMemory = billingmemory.Name
	BillingDriverFile   = billingfile.Name
)

// billingExportConfig is the billing exporter configuration (zero fields take the
// defaults).
func (c *Config) billingExportConfig() billingexport.Config {
	return billingexport.Config{
		Interval: c.BillingExportInterval, Grace: c.BillingExportGrace,
		LookbackDays: c.BillingExportLookbackDays, BatchSize: c.BillingExportBatch,
	}
}

// validateBilling checks the CONCORD_BILLING_* variables.
func (c *Config) validateBilling() []error {
	switch c.BillingDriver {
	case BillingDriverOff:
		return nil
	case BillingDriverMemory:
		if c.Env == config.EnvProd {
			return []error{config.Invalid("BILLING_DRIVER", "memory forgets every report on restart; use file in production")}
		}
	case BillingDriverFile:
		if c.BillingFilePath == "" {
			return []error{config.Invalid("BILLING_FILE_PATH", "is required when BILLING_DRIVER is file")}
		}
	default:
		return []error{config.Invalid("BILLING_DRIVER", fmt.Sprintf("unknown driver %q (off, memory, file)", c.BillingDriver))}
	}
	if c.BillingExportInterval < 0 || c.BillingExportGrace < 0 || c.BillingExportLookbackDays < 0 || c.BillingExportBatch < 0 {
		return []error{config.Invalid("BILLING_EXPORT_*", "must not be negative (0 uses the default)")}
	}
	if err := c.billingExportConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("BILLING_EXPORT_*", err.Error())}
	}
	return nil
}

// buildBillingProvider returns the configured driver (nil when billing is
// off) and what closes it.
func buildBillingProvider(cfg Config, clk clock.Clock) (billing.Provider, io.Closer, error) {
	switch cfg.BillingDriver {
	case BillingDriverOff:
		return nil, nil, nil
	case BillingDriverMemory:
		return billingmemory.New(), nil, nil
	case BillingDriverFile:
		provider, err := billingfile.Open(cfg.BillingFilePath, clk.Now)
		if err != nil {
			return nil, nil, fmt.Errorf("app: CONCORD_BILLING_FILE_PATH: %w", err)
		}
		return provider, provider, nil
	default:
		return nil, nil, errors.New("app: unknown billing driver")
	}
}

// addBilling wires the usage exporter when CONCORD_BILLING_DRIVER is set.
func (c *Core) addBilling(cfg Config, drivers Drivers, clk clock.Clock, log *slog.Logger) error {
	provider, closer, err := buildBillingProvider(cfg, clk)
	if err != nil || provider == nil {
		return err
	}
	c.billingCloser = closer
	c.BillingExporter, err = billingexport.New(billingexport.Deps{
		Billing: drivers.Stores.Billing, Organizations: drivers.Stores.Organizations, Provider: provider,
		Clock: clk, Logger: log, Meter: drivers.Meter,
	}, cfg.billingExportConfig())
	if err != nil {
		return fmt.Errorf("app: billing export: %w", err)
	}
	log.Info("billing export enabled", "billing_driver", provider.Name(), "interval", c.BillingExporter.Config().Interval.String())
	return nil
}

// closeBilling closes the billing driver.
func (c *Core) closeBilling() error {
	if c.billingCloser == nil {
		return nil
	}
	if err := c.billingCloser.Close(); err != nil {
		return fmt.Errorf("app: close billing driver: %w", err)
	}
	return nil
}
