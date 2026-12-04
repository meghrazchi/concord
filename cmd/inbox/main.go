// Command inbox is concord-inbox: it provisions Stalwart mailboxes, handles inbound events and indexes search (docs/INBOX.md).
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
	os.Exit(service.Main(context.Background(), service.Program{Name: "concord-inbox"}))
}
