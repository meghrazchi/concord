// Command scheduler is concord-scheduler: it dispatches cron, time-zone and delayed sends.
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
	os.Exit(service.Main(context.Background(), service.Program{Name: "concord-scheduler"}))
}
