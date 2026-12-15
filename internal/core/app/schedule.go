package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/campaign"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/core/template"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// SchedulerEnv holds the scheduled send settings (ARCHITECTURE.md 4.5).
type SchedulerEnv struct {
	// SchedulerToken is the service token concord-scheduler presents to
	// SchedulerService (CONCORD_SCHEDULER_TOKEN, at least 32 bytes,
	// different from every other service token). Unset, SchedulerService is
	// not served: tenants can create schedules but nothing runs them.
	SchedulerToken string `env:"SCHEDULER_TOKEN"`
}

// validateScheduler checks the scheduler variables.
func (c *Config) validateScheduler() []error {
	token := c.SchedulerToken
	if token == "" {
		return nil
	}
	switch {
	case len(token) < rpc.MinServiceTokenBytes:
		return []error{config.Invalid("SCHEDULER_TOKEN", "must be at least 32 bytes")}
	case token == c.WorkerToken || token == c.ConsoleToken || token == c.EdgeToken || token == c.ReportsToken ||
		token == c.InboxToken || token == c.RelayToken || token == c.AdminToken:
		return []error{config.Invalid("SCHEDULER_TOKEN",
			"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN, CONCORD_EDGE_TOKEN, CONCORD_REPORTS_TOKEN, "+
				"CONCORD_INBOX_TOKEN, CONCORD_RELAY_TOKEN and CONCORD_ADMIN_TOKEN")}
	}
	return nil
}

// addCampaigns serves CampaignService. A campaign's send time is a schedule,
// so the campaign use case runs the schedule's campaign runs (fan-out) and
// sends every message through the message service with its policy gates.
func addCampaigns(drivers Drivers, services *rpc.Services, schedules *schedule.Service, msgs *message.Service, templates *template.Service,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	svc, err := campaign.New(campaign.Deps{
		Campaigns: drivers.Stores.Campaigns, Contacts: drivers.Stores.Contacts, Schedules: drivers.Stores.Schedules,
		Domains: drivers.Stores.Domains, Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency, Sender: msgs,
		Templates: templates, Scheduler: schedules, IDs: ids, Clock: clk, Audit: rec, Logger: log, Meter: drivers.Meter,
	})
	if err != nil {
		return fmt.Errorf("app: campaigns: %w", err)
	}
	schedules.SetCampaignRunner(svc)
	services.Campaigns = rpc.NewCampaignHandler(svc, log)
	return nil
}

// addSchedules serves the tenant ScheduleService and, with
// CONCORD_SCHEDULER_TOKEN, the scheduler-only SchedulerService. Scheduled
// messages go through the message service, so every policy gate applies, and the template
// service checks template payloads at creation.
func addSchedules(cfg Config, drivers Drivers, services *rpc.Services, msgs *message.Service, templates *template.Service, ids ports.IDGenerator,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	svc, err := schedule.New(schedule.Deps{
		Schedules: drivers.Stores.Schedules, Domains: drivers.Stores.Domains, Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency,
		Sender: msgs, Templates: templates, Locker: drivers.ScheduleLocker, IDs: ids, Clock: clk, Audit: rec, Logger: log, Meter: drivers.Meter,
	})
	if err != nil {
		return fmt.Errorf("app: schedules: %w", err)
	}
	handler := rpc.NewScheduleHandler(svc, svc, log)
	services.Schedules = handler
	if err := addCampaigns(drivers, services, svc, msgs, templates, ids, clk, rec, log); err != nil {
		return err
	}
	if cfg.SchedulerToken == "" {
		return nil
	}
	auth, err := rpc.NewServiceToken(rpc.SchedulerService, cfg.SchedulerToken)
	if err != nil {
		return fmt.Errorf("CONCORD_SCHEDULER_TOKEN: %w", err)
	}
	services.SchedulerAuthenticator = auth
	services.Scheduler = handler
	return nil
}
