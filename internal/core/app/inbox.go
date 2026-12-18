package app

import (
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/mailscan"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/provision"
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
	// RelayToken is the service token concord-smtp presents to
	// MailboxRelayService, the in-cluster relay for mailbox users' outbound
	// mail (CONCORD_RELAY_TOKEN, at least 32 bytes, different from every
	// other service token). Unset, MailboxRelayService is not served and the
	// relay port of concord-smtp cannot deliver.
	RelayToken string `env:"RELAY_TOKEN"`
	// ImportScanMailboxPerMinute and ImportScanOrgPerMinute bound the
	// malware scans of imported mail (MailScanService) one mailbox and one
	// organization may start per minute
	// (CONCORD_IMPORT_SCAN_MAILBOX_PER_MINUTE, CONCORD_IMPORT_SCAN_ORG_PER_MINUTE;
	// zero uses the default).
	ImportScanMailboxPerMinute int `env:"IMPORT_SCAN_MAILBOX_PER_MINUTE" envDefault:"600"`
	ImportScanOrgPerMinute     int `env:"IMPORT_SCAN_ORG_PER_MINUTE" envDefault:"3000"`
}

// validateInbox checks the inbox variables.
func (c *Config) validateInbox() []error {
	errs := c.validateSearch()
	if t := c.InboxToken; t != "" {
		switch {
		case len(t) < rpc.MinServiceTokenBytes:
			errs = append(errs, config.Invalid("INBOX_TOKEN", "must be at least 32 bytes"))
		case t == c.WorkerToken || t == c.ConsoleToken || t == c.EdgeToken || t == c.ReportsToken:
			errs = append(errs, config.Invalid("INBOX_TOKEN",
				"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN, CONCORD_EDGE_TOKEN and CONCORD_REPORTS_TOKEN"))
		}
	}
	if t := c.RelayToken; t != "" {
		switch {
		case len(t) < rpc.MinServiceTokenBytes:
			errs = append(errs, config.Invalid("RELAY_TOKEN", "must be at least 32 bytes"))
		case t == c.WorkerToken || t == c.ConsoleToken || t == c.EdgeToken || t == c.ReportsToken || t == c.InboxToken:
			errs = append(errs, config.Invalid("RELAY_TOKEN",
				"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN, CONCORD_EDGE_TOKEN, CONCORD_REPORTS_TOKEN and CONCORD_INBOX_TOKEN"))
		}
	}
	return append(errs, c.validateImportScan()...)
}

// validateImportScan checks the scan limits of imported mail (zero is the
// default).
func (c *Config) validateImportScan() []error {
	if c.ImportScanMailboxPerMinute < 0 || c.ImportScanOrgPerMinute < 0 {
		return []error{config.Invalid("IMPORT_SCAN_MAILBOX_PER_MINUTE", "and CONCORD_IMPORT_SCAN_ORG_PER_MINUTE must not be negative")}
	}
	return nil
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
// (FeedbackIngestService), the inbox services and the scan of imported mail.
func (c *Core) addInbound(cfg Config, d Drivers, services *rpc.Services, msgs *message.Service, tokens *feedback.Tokens,
	hosts ports.HostResolver, limiter ports.RateLimiter, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if err := c.addFeedback(cfg, d, services, tokens, ids, clk, log); err != nil {
		return err
	}
	if err := c.addInbox(cfg, d, services, msgs, hosts, ids, clk, rec, log); err != nil {
		return err
	}
	return addImportScan(cfg, d, services, limiter, rec, log)
}

// addInbox wires the inbox use cases: the tenant InboxService whenever
// keys and a host resolver exist (route secrets are sealed and route hosts
// resolved), InboxSyncService with CONCORD_INBOX_TOKEN and
// MailboxRelayService with CONCORD_RELAY_TOKEN.
func (c *Core) addInbox(cfg Config, drivers Drivers, services *rpc.Services, msgs *message.Service, hosts ports.HostResolver, ids ports.IDGenerator,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if drivers.Keys == nil || hosts == nil {
		if cfg.InboxToken != "" {
			return errors.New("CONCORD_INBOX_TOKEN: requires CONCORD_KEYS_DRIVER and a DNS resolver (route secrets are sealed)")
		}
		if cfg.RelayToken != "" {
			return errors.New("CONCORD_RELAY_TOKEN: requires CONCORD_KEYS_DRIVER and a DNS resolver (the relay resolves mailboxes with the inbox service)")
		}
		return nil
	}
	stores := drivers.Stores
	var limits provision.Limits // a nil *settings.Service must not become a non-nil interface
	if c.Settings != nil {
		limits = c.Settings
	}
	svc, err := inbox.New(inbox.Deps{
		Inbox: stores.Inbox, Domains: stores.Domains, Organizations: stores.Organizations, OrganizationPurge: stores.OrganizationPurge, Tx: drivers.Tx, Idempotency: stores.Idempotency, Keys: drivers.Keys, Resolver: hosts,
		IDs: ids, Clock: clk, Audit: rec, Policy: webhook.URLPolicy{AllowInsecure: cfg.WebhookAllowInsecure}, Logger: log,
		Search: drivers.Search, Limits: limits,
	})
	if err != nil {
		return fmt.Errorf("app: inbox: %w", err)
	}
	inboxHandler := rpc.NewInboxHandler(svc, log)
	services.Inbox = inboxHandler
	if credentials, ok := services.Credentials.(*rpc.CredentialHandler); ok {
		credentials.UseSharedAccess(svc) // the webmail proxy opens only the accounts the core names
	}
	// A mail client's SMTP session authenticates with a mailbox address and
	// an app password (concord-smtp forwards them as a mailbox bearer token).
	services.Authenticator = rpc.NewMailboxAuthenticator(services.Authenticator, svc)
	if cfg.InboxToken != "" {
		auth, err := rpc.NewServiceToken(rpc.InboxService, cfg.InboxToken)
		if err != nil {
			return fmt.Errorf("CONCORD_INBOX_TOKEN: %w", err)
		}
		services.InboxAuthenticator = auth
		services.InboxSync = inboxHandler
	}
	if cfg.RelayToken != "" {
		auth, err := rpc.NewServiceToken(rpc.RelayService, cfg.RelayToken)
		if err != nil {
			return fmt.Errorf("CONCORD_RELAY_TOKEN: %w", err)
		}
		msgs.EnableRelay(svc, stores.Organizations)
		services.RelayAuthenticator = auth
		services.Relay = rpc.NewRelayHandler(msgs, log)
	}
	return nil
}

// addImportScan serves MailScanService, the malware scan of mail a mailbox
// user imports. It needs the mailbox app password authenticator that
// addInbox installs, so it is served only when the inbox is.
func addImportScan(cfg Config, d Drivers, services *rpc.Services, limiter ports.RateLimiter, rec *audit.Recorder, log *slog.Logger) error {
	if services.Inbox == nil {
		return nil
	}
	svc, err := mailscan.New(mailscan.Deps{
		Scanner: d.Scanner, Limiter: limiter, Tx: d.Tx, Audit: rec, Meter: d.Meter, Logger: log,
	}, mailscan.Config{
		MaxMessageBytes: cfg.MaxMessageBytes, MailboxPerMinute: cfg.ImportScanMailboxPerMinute, OrgPerMinute: cfg.ImportScanOrgPerMinute,
	})
	if err != nil {
		return fmt.Errorf("app: mail scan: %w", err)
	}
	services.MailScan = rpc.NewMailScanHandler(svc, log)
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
