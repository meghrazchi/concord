// Command concordctl is the Concord operator CLI. Subcommands live in
// internal/ctl.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/ctl"
)

func main() {
	os.Exit(ctl.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}
