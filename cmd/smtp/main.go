// Command smtp is concord-smtp, the authenticated SMTP submission service on
// ports 587 (STARTTLS) and 465 (implicit TLS); see docs/SMTP.md and ADR-015.
//
// main only loads the configuration and wires internal/smtpd into the shared
// bootstrap (internal/platform/service): logging, telemetry, /livez /readyz
// /metrics on the admin address, and the graceful shutdown contract, under
// which open SMTP sessions are drained before the process exits.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/smtpd"
)

func main() {
	os.Exit(run(context.Background()))
}

func run(ctx context.Context) int {
	p := service.Program{Name: smtpd.ServiceName}
	var cfg smtpd.Config
	if err := config.Load(&cfg, config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})); err != nil {
		return service.ReportConfigError(p, err)
	}
	return service.RunProgram(ctx, p, cfg.Base, smtpd.Setup(cfg))
}
