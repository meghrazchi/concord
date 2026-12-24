// Command staff-console is concord-staff-console: it serves the staff
// console (ADR-026), a Next.js static export (web-staff/) baked into the
// image's ko data directory (ADR-007 addendum "serving the static exports in
// the cluster").
//
// It is reachable only through the Zero Trust connector (its NetworkPolicy
// admits no other peer), which also routes /admin/v1 to concord-api
// --role=admin. The serving logic is internal/consoleserver, shared with
// cmd/console.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/consoleserver"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// serviceName is the default CONCORD_SERVICE_NAME.
const serviceName = "concord-staff-console"

func main() { os.Exit(run(context.Background(), nil)) }

// run serves the export (environ replaces the process environment when
// non-nil).
func run(ctx context.Context, environ map[string]string) int {
	return consoleserver.Run(ctx, service.Program{Name: serviceName}, environ)
}
