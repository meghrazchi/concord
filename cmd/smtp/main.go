// Command smtp is concord-smtp, the SMTP submission service on ports 465/587 and the internal 2525 relay (docs/SMTP.md). The SMTP listeners arrive with internal/smtpd; this binary currently runs the shared HTTP bootstrap only.
//
// main only wires the shared bootstrap (internal/platform/service): base
// configuration, logging, telemetry, /livez /readyz /metrics on the admin
// address, and the graceful shutdown contract. Adapter logic lives in
// internal/... packages.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/platform/service"
)

func main() {
	os.Exit(service.Main(context.Background(), service.Program{Name: "concord-smtp"}))
}
