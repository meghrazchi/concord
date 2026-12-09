package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// ReputationEnv holds the sending-reputation settings (CONCORD_REPUTATION_*
// and CONCORD_EGRESS_INVENTORY_FILE; docs/DELIVERABILITY.md §4–§5). Zero
// values take the defaults of package reputation, which follow ADR-008.
type ReputationEnv struct {
	// EgressInventoryFile is the egress IP inventory and warmup schedule
	// (CONCORD_EGRESS_INVENTORY_FILE, JSON; deploy/kumomta/egress-inventory.json
	// mounted from the Helm values). It is parsed at startup and synced into
	// the store by the reputation loop, which retries until it succeeds;
	// empty leaves the stored inventory as it is (no warmup caps when none is
	// stored). Required with CONCORD_TRANSPORT_DRIVER=kumomta in prod.
	EgressInventoryFile string `env:"EGRESS_INVENTORY_FILE"`
	// ReputationBounceWarn and ReputationBounceTrip are the hard-bounce
	// rates that warn and trip a breaker (CONCORD_REPUTATION_BOUNCE_*).
	ReputationBounceWarn float64 `env:"REPUTATION_BOUNCE_WARN"`
	// ReputationBounceTrip trips above it (default 0.04).
	ReputationBounceTrip float64 `env:"REPUTATION_BOUNCE_TRIP"`
	// ReputationComplaintWarn and ReputationComplaintTrip are the
	// complaint rates (CONCORD_REPUTATION_COMPLAINT_*).
	ReputationComplaintWarn float64 `env:"REPUTATION_COMPLAINT_WARN"`
	// ReputationComplaintTrip trips above it (default 0.0008).
	ReputationComplaintTrip float64 `env:"REPUTATION_COMPLAINT_TRIP"`
	// ReputationMinAttempts is the final outcomes a bounce rate needs
	// (CONCORD_REPUTATION_MIN_ATTEMPTS, default 100).
	ReputationMinAttempts int64 `env:"REPUTATION_MIN_ATTEMPTS"`
	// ReputationMinDelivered is the deliveries a complaint rate needs
	// (CONCORD_REPUTATION_MIN_DELIVERED, default 1000).
	ReputationMinDelivered int64 `env:"REPUTATION_MIN_DELIVERED"`
	// ReputationCooldown is the first trip's cool-down before half-open
	// (CONCORD_REPUTATION_COOLDOWN, default 1h; doubles per trip).
	ReputationCooldown time.Duration `env:"REPUTATION_COOLDOWN"`
	// ReputationHalfOpenHourlyLimit is the recipients per hour of a
	// half-open subject (CONCORD_REPUTATION_HALF_OPEN_HOURLY_LIMIT,
	// default 100).
	ReputationHalfOpenHourlyLimit int `env:"REPUTATION_HALF_OPEN_HOURLY_LIMIT"`
	// ReputationAnomalyMultiplier and ReputationAnomalyFloor shape the
	// volume anomaly limit: max(floor, multiplier × 7-day hourly p95)
	// (CONCORD_REPUTATION_ANOMALY_*, defaults 5 and 1000).
	ReputationAnomalyMultiplier float64 `env:"REPUTATION_ANOMALY_MULTIPLIER"`
	// ReputationAnomalyFloor is the smallest anomaly limit.
	ReputationAnomalyFloor int64 `env:"REPUTATION_ANOMALY_FLOOR"`
}

// reputationConfig is the reputation configuration (zero fields take the
// defaults).
func (c *Config) reputationConfig() reputation.Config {
	r := c.ReputationEnv
	return reputation.Config{
		BounceWarn: r.ReputationBounceWarn, BounceTrip: r.ReputationBounceTrip,
		ComplaintWarn: r.ReputationComplaintWarn, ComplaintTrip: r.ReputationComplaintTrip,
		MinAttempts: r.ReputationMinAttempts, MinDelivered: r.ReputationMinDelivered,
		Cooldown: r.ReputationCooldown, HalfOpenHourlyLimit: r.ReputationHalfOpenHourlyLimit,
		AnomalyMultiplier: r.ReputationAnomalyMultiplier, AnomalyFloor: r.ReputationAnomalyFloor,
	}
}

// validateReputation checks the CONCORD_REPUTATION_* variables and the
// inventory file.
func (c *Config) validateReputation() []error {
	r := c.ReputationEnv
	var errs []error
	if r.ReputationBounceWarn < 0 || r.ReputationBounceTrip < 0 || r.ReputationComplaintWarn < 0 ||
		r.ReputationComplaintTrip < 0 || r.ReputationMinAttempts < 0 || r.ReputationMinDelivered < 0 ||
		r.ReputationCooldown < 0 || r.ReputationHalfOpenHourlyLimit < 0 || r.ReputationAnomalyMultiplier < 0 ||
		r.ReputationAnomalyFloor < 0 {
		errs = append(errs, config.Invalid("REPUTATION_*", "must not be negative (0 uses the default)"))
	} else if err := c.reputationConfig().Validate(); err != nil {
		errs = append(errs, config.Invalid("REPUTATION_*", err.Error()))
	}
	if c.Env == config.EnvProd && c.TransportDriver == kumomta.Name && r.EgressInventoryFile == "" {
		errs = append(errs, config.Invalid("EGRESS_INVENTORY_FILE",
			"is required when CONCORD_ENV=prod and CONCORD_TRANSPORT_DRIVER=kumomta (IP warmup)"))
	}
	return errs
}

// readInventory reads and validates CONCORD_EGRESS_INVENTORY_FILE.
func readInventory(path string) ([]model.EgressIP, model.WarmupSchedule, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, model.WarmupSchedule{}, fmt.Errorf("CONCORD_EGRESS_INVENTORY_FILE: %w", err)
	}
	defer f.Close()
	ips, schedule, err := reputation.ParseInventory(f)
	if err != nil {
		return nil, model.WarmupSchedule{}, fmt.Errorf("CONCORD_EGRESS_INVENTORY_FILE: %w", err)
	}
	return ips, schedule, nil
}

// buildReputation wires the reputation service and the warmup over d's
// stores; events publishes breaker transitions as webhooks (nil: none). A
// declared inventory (CONCORD_EGRESS_INVENTORY_FILE) is synced by the
// reputation loop.
func buildReputation(cfg Config, drivers Drivers, events ports.ReputationEvents, ids ports.IDGenerator,
	clk clock.Clock, log *slog.Logger,
) (*reputation.Service, *reputation.Warmup, error) {
	if drivers.Reputation == nil || drivers.Egress == nil {
		return nil, nil, errors.New("app: reputation: the reputation and egress stores are required")
	}
	svc, err := reputation.New(reputation.Deps{
		Store: drivers.Reputation, Tx: drivers.Tx, Events: events, Domains: drivers.Stores.Domains, IDs: ids, Clock: clk,
		Logger: log, Meter: drivers.Meter,
	}, cfg.reputationConfig())
	if err != nil {
		return nil, nil, fmt.Errorf("app: reputation: %w", err)
	}
	schedule := model.DefaultWarmupSchedule()
	var declared []model.EgressIP
	if cfg.EgressInventoryFile != "" {
		if declared, schedule, err = readInventory(cfg.EgressInventoryFile); err != nil {
			return nil, nil, err
		}
	}
	warmup, err := reputation.NewWarmup(drivers.Egress, svc, schedule)
	if err != nil {
		return nil, nil, fmt.Errorf("app: warmup: %w", err)
	}
	if cfg.EgressInventoryFile != "" {
		warmup.Declare(declared)
	}
	return svc, warmup, nil
}

// reputationEvents returns the webhook publisher of breaker transitions
// when webhooks are on.
func reputationEvents(fanout *webhook.Fanout) ports.ReputationEvents {
	if fanout == nil {
		return nil
	}
	return webhook.ReputationEvents{Fanout: fanout}
}

// runReputation is the reputation loop: inventory sync, breaker sweep and
// warmup decisions.
func (c *Core) runReputation(ctx context.Context) error {
	if err := reputation.Run(ctx, c.Reputation, c.Warmup); err != nil {
		return fmt.Errorf("app: reputation loop: %w", err)
	}
	return nil
}
