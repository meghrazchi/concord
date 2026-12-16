package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// creditsConfig is the credits job configuration (zero fields take the
// defaults).
func (c *Config) creditsConfig() credits.Config {
	return credits.Config{Interval: c.CreditsInterval}
}

// validateCredits checks CONCORD_CREDITS_INTERVAL.
func (c *Config) validateCredits() []error {
	if c.CreditsInterval < 0 {
		return []error{config.Invalid("CREDITS_INTERVAL", "must not be negative (0 uses the default)")}
	}
	if err := c.creditsConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("CREDITS_INTERVAL", err.Error())}
	}
	return nil
}

// addCredits wires the credit ledger service and turns on CreditService for
// organizations. It is independent of the billing driver: gifts and
// reversals are staff actions that need no payment provider. It needs the
// settings catalog (the grant cap and the purchase bounds) and does nothing
// without it. The staff RPCs and the periodic expiry and consistency check
// are turned on where AdminService and the loops are wired.
func (c *Core) addCredits(cfg Config, drivers Drivers, services *rpc.Services, clk clock.Clock, rec *audit.Recorder, log *slog.Logger) error {
	if c.Settings == nil {
		return nil
	}
	var err error
	c.Credits, err = credits.New(credits.Deps{
		Tx: drivers.Tx, Credits: drivers.Stores.Credits, Orgs: drivers.Stores.Organizations, Settings: c.Settings, Audit: rec,
		IDs: idgen.New(clk), Clock: clk, Logger: log, Meter: drivers.Meter,
	}, cfg.creditsConfig())
	if err != nil {
		return fmt.Errorf("app: credits: %w", err)
	}
	services.Credits = rpc.NewCreditHandler(c.Credits, log)
	return nil
}
