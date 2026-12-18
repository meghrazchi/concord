package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/template"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// buildMessages wires the template service and the message service that
// renders templates for template_slug sends. The template service lints
// with the policy engine's content rules, so there is one content scorer,
// and its MJML engine comes from the drivers (cmd/core supplies it).
func buildMessages(cfg Config, drivers Drivers, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder,
	engine *policy.Engine, notify func(), log *slog.Logger,
) (*message.Service, *template.Service, error) {
	templates, err := template.New(template.Deps{
		Templates: drivers.Stores.Templates, Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency, IDs: ids, Clock: clk, Audit: rec,
		Compiler: template.NewCompiler(drivers.MJML, template.NewSandbox(template.Limits{})),
		Lint:     engine, Logger: log,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: templates: %w", err)
	}
	msgs, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: drivers.Stores.Messages, Idempotency: drivers.Stores.Idempotency,
		Transactor: drivers.Tx, Blobs: drivers.Blobs, Policy: engine, IDs: ids, Clock: clk, Logger: log,
		MaxMessageBytes: cfg.MaxMessageBytes, Notify: notify, Lint: engine, Templates: templates,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: messages: %w", err)
	}
	return msgs, templates, nil
}
