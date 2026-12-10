// Command inbox is concord-inbox: it reconciles Stalwart's mailboxes,
// aliases and domains to the inbox state the Mail Core owns, and serves
// Stalwart's MTA hook (recipient checks, ClamAV verdicts, inbound routes
// and DMARC/TLS-RPT report forwarding) (internal/inbox, docs/INBOX.md).
//
// main only loads the configuration and wires internal/inbox into the
// shared bootstrap (internal/platform/service): logging, telemetry, /livez
// /readyz /metrics on the admin address, and the graceful shutdown
// contract, under which the reconcile loop stops before the process exits.
// The public listener serves only the MTA hook.
//
// With a command as its first argument (reindex, search-erase) the binary is
// an operator tool instead of the service: it runs the command with the
// service's environment and exits (docs/INBOX.md section 7).
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/inbox"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

func main() {
	if inbox.IsAdminCommand(os.Args[1:]) {
		os.Exit(inbox.RunAdmin(context.Background(), os.Args[1:], nil, os.Stdout, os.Stderr))
	}
	os.Exit(run(context.Background(), nil))
}

// run loads the configuration (environ replaces the process environment
// when non-nil) and runs the service.
func run(ctx context.Context, environ map[string]string) int {
	p := service.Program{Name: inbox.ServiceName}
	var cfg inbox.Config
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": p.Name})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(p, err)
	}
	return service.RunProgram(ctx, p, cfg.Base, inbox.Setup(cfg))
}
