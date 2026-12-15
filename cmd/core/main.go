// Command core is concord-core, the Mail Core (ADR-013): the only owner of
// tenant state and send policy. main only calls the composition root in
// internal/core/app, which selects drivers from configuration.
package main

import (
	"context"
	"os"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/core/template/mjmlwasm"
)

func main() {
	os.Exit(app.Main(context.Background(), app.Options{Args: os.Args[1:], MJML: mjmlwasm.New(mjmlwasm.Options{})}))
}
