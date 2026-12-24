// Command console is concord-console: it serves the organization console and
// webmail, a Next.js static export (web/) baked into the image's ko data
// directory (ADR-007 addendum "serving the static exports in the cluster").
//
// The ingress sends the console host's API paths to concord-api and
// everything else here. The serving logic is internal/consoleserver, shared
// with cmd/staff-console.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/consoleserver"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// serviceName is the default CONCORD_SERVICE_NAME.
const serviceName = "concord-console"

func main() { os.Exit(run(context.Background(), nil)) }

// run serves the export (environ replaces the process environment when
// non-nil).
func run(ctx context.Context, environ map[string]string) int {
	return consoleserver.Run(ctx, service.Program{Name: serviceName}, environ)
}
