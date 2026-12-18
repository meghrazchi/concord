package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// buildSettings builds the settings catalog (ADR-032) over the stores. The
// policy gates read the per-tenant limits through it, so a staff override
// changes what they enforce. An organization without a plan keeps its own
// DailySendQuota and the MCP hourly budget of CONCORD_MCP_HOURLY_BUDGET as
// the plan layer of those limits, the behavior from before the catalog
// (ADR-027 addendum). That variable stays the only source of this default;
// it is not a second source next to the catalog.
func buildSettings(cfg Config, drivers Drivers, plans *plan.Catalog, clk clock.Clock, rec *audit.Recorder, log *slog.Logger) (*settings.Service, error) {
	svc, err := settings.New(settings.Deps{
		Settings: drivers.Stores.Settings, Orgs: drivers.Stores.Organizations, Tx: drivers.Tx, Audit: rec, Clock: clk, Plans: plans,
		UnplannedDefaults: map[string]int64{settings.KeyMCPHourlyBudget: int64(cfg.MCPHourlyBudget)}, Logger: log,
	})
	if err != nil {
		return nil, fmt.Errorf("app: settings: %w", err)
	}
	return svc, nil
}
