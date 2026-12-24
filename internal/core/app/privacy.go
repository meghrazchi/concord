package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/privacy"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// addPrivacy serves PrivacyService and builds the export runner Start runs.
// The archives live in the blob store, so both need one.
func (c *Core) addPrivacy(drivers Drivers, services *rpc.Services, ids ports.IDGenerator, clk clock.Clock,
	rec *audit.Recorder, log *slog.Logger,
) error {
	if drivers.Blobs == nil || drivers.Stores.Privacy == nil {
		return nil
	}
	svc, err := privacy.NewService(privacy.Deps{
		Tx: drivers.Tx, Exports: drivers.Stores.Privacy, Blobs: drivers.Blobs, IDs: ids, Clock: clk, Audit: rec,
	})
	if err != nil {
		return fmt.Errorf("app: privacy: %w", err)
	}
	services.Privacy = rpc.NewPrivacyHandler(svc, log)
	c.PrivacyExports, err = privacy.NewRunner(privacy.RunnerDeps{
		Tx: drivers.Tx, Exports: drivers.Stores.Privacy, Identity: drivers.Identity, Blobs: drivers.Blobs,
		Clock: clk, Audit: rec, Logger: log, Meter: drivers.Meter,
	})
	if err != nil {
		return fmt.Errorf("app: privacy exports: %w", err)
	}
	return nil
}
