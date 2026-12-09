package app

import (
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/backend"
)

// InboxEnv holds the inbox settings (docs/INBOX.md).
type InboxEnv struct {
	// InboxToken is the service token concord-inbox presents to
	// InboxSyncService (CONCORD_INBOX_TOKEN, at least 32 bytes, different
	// from every other service token). Unset, InboxSyncService is not
	// served and nothing reconciles Stalwart.
	InboxToken string `env:"INBOX_TOKEN"`
	// Search selects and configures the mail search backend that serves
	// SearchMail (CONCORD_SEARCH_*, docs/INBOX.md section 7). The core
	// only searches, so with the meilisearch driver it needs the search
	// key (CONCORD_SEARCH_SEARCH_KEY), never the indexing key.
	Search backend.Config
}

// validateInbox checks the inbox variables.
func (c *Config) validateInbox() []error {
	errs := c.validateSearch()
	t := c.InboxToken
	switch {
	case t == "":
	case len(t) < rpc.MinServiceTokenBytes:
		errs = append(errs, config.Invalid("INBOX_TOKEN", "must be at least 32 bytes"))
	case t == c.WorkerToken || t == c.ConsoleToken || t == c.EdgeToken || t == c.ReportsToken:
		errs = append(errs, config.Invalid("INBOX_TOKEN",
			"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN, CONCORD_EDGE_TOKEN and CONCORD_REPORTS_TOKEN"))
	}
	return errs
}

// validateSearch checks what the core needs of the search backend: the
// meilisearch driver must come with the key that signs tenant tokens.
func (c *Config) validateSearch() []error {
	if c.Search.Driver == backend.DriverMeilisearch && c.Search.SearchKey == "" {
		return []error{config.Invalid("SEARCH_SEARCH_KEY", "required by the core with CONCORD_SEARCH_DRIVER=meilisearch")}
	}
	return nil
}

// addInbound wires what serves inbound mail: report ingestion
// (FeedbackIngestService) and the inbox services.
func (c *Core) addInbound(cfg Config, d Drivers, services *rpc.Services, tokens *feedback.Tokens,
	hosts ports.HostResolver, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if err := c.addFeedback(cfg, d, services, tokens, ids, clk, log); err != nil {
		return err
	}
	return addInbox(cfg, d, services, hosts, ids, clk, rec, log)
}

// addInbox wires the inbox use cases: the tenant InboxService whenever
// keys and a host resolver exist (route secrets are sealed and route hosts
// resolved), and InboxSyncService with CONCORD_INBOX_TOKEN.
func addInbox(cfg Config, drivers Drivers, services *rpc.Services, hosts ports.HostResolver, ids ports.IDGenerator,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if drivers.Keys == nil || hosts == nil {
		if cfg.InboxToken != "" {
			return errors.New("CONCORD_INBOX_TOKEN: requires CONCORD_KEYS_DRIVER and a DNS resolver (route secrets are sealed)")
		}
		return nil
	}
	s := drivers.Stores
	svc, err := inbox.New(inbox.Deps{
		Inbox: s.Inbox, Domains: s.Domains, Tx: drivers.Tx, Idempotency: s.Idempotency, Keys: drivers.Keys, Resolver: hosts,
		IDs: ids, Clock: clk, Audit: rec, Policy: webhook.URLPolicy{AllowInsecure: cfg.WebhookAllowInsecure},
		Search: drivers.Search,
	})
	if err != nil {
		return fmt.Errorf("app: inbox: %w", err)
	}
	h := rpc.NewInboxHandler(svc, log)
	services.Inbox = h
	if cfg.InboxToken != "" {
		auth, err := rpc.NewServiceToken(rpc.InboxService, cfg.InboxToken)
		if err != nil {
			return fmt.Errorf("CONCORD_INBOX_TOKEN: %w", err)
		}
		services.InboxAuthenticator = auth
		services.InboxSync = h
	}
	return nil
}

// openSearch builds the mail search backend of CONCORD_SEARCH_DRIVER. The
// core only searches; indexing is concord-inbox's. CONCORD_SEARCH_DRIVER=none
// turns search off: SearchMail then answers unavailable.
func openSearch(cfg Config, meters metric.MeterProvider) (search.Searcher, error) {
	if !cfg.Search.Enabled() {
		return nil, nil //nolint:nilnil // search is off: no searcher, no error
	}
	index, err := backend.Open(cfg.Search, backend.Options{Env: cfg.Env, MeterProvider: meters})
	if err != nil {
		return nil, fmt.Errorf("app: search: %w", err)
	}
	return index, nil
}
