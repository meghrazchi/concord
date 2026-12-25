package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/oidc"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// consoleEnabled reports whether the console identity plane is served.
func (c *Config) consoleEnabled() bool { return c.ConsoleToken != "" }

// validateConsole checks the CONCORD_CONSOLE_* and CONCORD_IDENTITY_*
// variables. Messages never include the URL or the token.
func (c *Config) validateConsole() []error {
	if !c.consoleEnabled() {
		return nil
	}
	var errs []error
	prod := c.Env == config.EnvProd
	if len(c.ConsoleToken) < rpc.MinServiceTokenBytes {
		errs = append(errs, config.Invalid("CONSOLE_TOKEN", "must be at least 32 bytes"))
	}
	if c.ConsoleToken == c.WorkerToken {
		errs = append(errs, config.Invalid("CONSOLE_TOKEN", "must differ from CONCORD_WORKER_TOKEN"))
	}
	if c.KeysDriver == "" {
		errs = append(errs, config.Invalid("KEYS_DRIVER", "is required when CONCORD_CONSOLE_TOKEN is set (TOTP secrets are sealed)"))
	}
	if c.StoreDriver == storepg.Name {
		switch {
		case strings.TrimSpace(c.IdentityDatabaseURL) == "":
			errs = append(errs, config.Invalid("IDENTITY_DATABASE_URL", "is required with CONCORD_STORE_DRIVER=postgres and CONCORD_CONSOLE_TOKEN"))
		case c.identityPoolConfig().Validate() != nil:
			errs = append(errs, config.Invalid("IDENTITY_DATABASE_URL", "is not a valid PostgreSQL connection string"))
		}
	}
	return append(errs, c.validateConsoleMail(prod)...)
}

// validateConsoleMail checks the platform sender and the link base URL.
func (c *Config) validateConsoleMail(prod bool) []error {
	var errs []error
	if c.IdentityMailOrgID != "" || c.IdentityMailFrom != "" || prod {
		if _, err := model.ParseOrgID(c.IdentityMailOrgID); err != nil {
			errs = append(errs, config.Invalid("IDENTITY_MAIL_ORG_ID", "must be the platform organization's ID (org_...); required when CONCORD_ENV=prod"))
		}
		if _, err := model.NormalizeEmail(c.IdentityMailFrom); err != nil {
			errs = append(errs, config.Invalid("IDENTITY_MAIL_FROM", "must be a bare address on a verified domain of the platform organization; required when CONCORD_ENV=prod"))
		}
	}
	u, err := url.Parse(c.ConsoleURL)
	switch {
	case c.ConsoleURL != "" && (err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http")):
		errs = append(errs, config.Invalid("CONSOLE_URL", "must be an absolute http(s) URL"))
	case prod && (c.ConsoleURL == "" || u.Scheme != "https"):
		errs = append(errs, config.Invalid("CONSOLE_URL", "must be an https URL when CONCORD_ENV=prod"))
	}
	return errs
}

// identityPoolConfig is the pool of the identity store: the same settings
// as the main pool, connecting as concord_identity.
func (c *Config) identityPoolConfig() storepg.PoolConfig {
	p := c.poolConfig()
	p.URL = c.IdentityDatabaseURL
	p.MaxConns = min(c.DatabaseMaxConns, 10)
	p.MinConns = min(c.DatabaseMinConns, p.MaxConns)
	return p
}

// addIdentity builds the identity store when the console is enabled: the
// memory driver over the memory organizations, or postgres over its own
// pool (concord_identity, the only role that reaches the platform tables).
func (d *Drivers) addIdentity(ctx context.Context, cfg Config) error {
	if !cfg.consoleEnabled() {
		return nil
	}
	if cfg.StoreDriver != storepg.Name {
		d.Identity = memory.NewIdentity(d.Stores.Organizations)
		if cfg.oauthEnabled() {
			d.OAuth = memory.NewOAuth(d.Identity)
		}
		return nil
	}
	pool, err := storepg.OpenPool(ctx, cfg.identityPoolConfig())
	if err != nil {
		return fmt.Errorf("CONCORD_IDENTITY_DATABASE_URL: %w", err)
	}
	opts := storepg.Options{StatementTimeout: cfg.DatabaseStatementTimeout}
	d.Identity = storepg.NewIdentityStore(pool, opts)
	if cfg.oauthEnabled() {
		// Codes and tokens are looked up by hash before their organization
		// is known, so the OAuth store shares the identity role and pool.
		d.OAuth = storepg.NewOAuthStore(pool, opts)
	}
	prev := d.Close
	d.Close = func(ctx context.Context) error {
		pool.Close()
		return prev(ctx)
	}
	return nil
}

// sender is what the platform mailer needs (implemented by
// *message.Service).
type sender interface {
	SendMessage(ctx context.Context, req *message.SendRequest) (message.Result, error)
}

// platformMailer sends identity e-mail as the platform organization
// through the normal message path, so it passes the send policy
// (suppressions, domain alignment, limits) like any other message.
type platformMailer struct {
	send sender
	org  model.OrgID
	from string
}

// Send implements identity.Mailer.
func (m platformMailer) Send(ctx context.Context, mail identity.Mail) error {
	ctx = rpc.WithPrincipal(ctx, model.Principal{
		OrgID: m.org, Kind: model.CredentialLive, Scopes: []model.Scope{model.ScopeSendTx},
	})
	_, err := m.send.SendMessage(ctx, &message.SendRequest{
		From: m.from, To: []string{mail.To}, Subject: mail.Subject, Text: mail.Text,
		IdempotencyKey: mail.IdempotencyKey, Stream: model.StreamTransactional,
		Tags: []string{"concord.identity"},
	})
	if err != nil {
		return fmt.Errorf("identity mail: %w", err)
	}
	return nil
}

// discardMailer drops identity e-mail (development without a platform
// organization); it logs that a mail was dropped, never its content.
type discardMailer struct{ log *slog.Logger }

// Send implements identity.Mailer.
func (m discardMailer) Send(ctx context.Context, mail identity.Mail) error {
	m.log.WarnContext(ctx, "identity mail dropped: CONCORD_IDENTITY_MAIL_ORG_ID is not set", "subject", mail.Subject)
	return nil
}

// addIdentityService serves IdentityService when the console is enabled.
// It returns the service (nil when the console is off), whose background
// steps the shutdown waits for.
func addIdentityService(cfg Config, drivers Drivers, services *rpc.Services, msgs sender, limiter ports.RateLimiter,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger, plans *plan.Catalog,
	access identity.AccessRules,
) (*identity.Service, error) {
	if !cfg.consoleEnabled() {
		return nil, nil //nolint:nilnil // no console, no service and no error.
	}
	if drivers.Identity == nil || drivers.Keys == nil {
		return nil, errors.New("app: CONCORD_CONSOLE_TOKEN: the identity store and a KeyManager are required")
	}
	var mailer identity.Mailer = discardMailer{log: log}
	if cfg.IdentityMailOrgID != "" {
		mailer = platformMailer{send: msgs, org: model.OrgID(cfg.IdentityMailOrgID), from: cfg.IdentityMailFrom}
	}
	svc, err := identity.New(identity.Deps{
		Store: drivers.Identity, Tx: drivers.Tx, Audit: rec, Keys: drivers.Keys,
		Limiter: limiter, Mailer: mailer, IDs: ids, Clock: clk, Logger: log, Plans: plans,
		Access: access, OIDC: oidc.New(oidc.Config{AllowInsecure: cfg.SSOAllowInsecure}),
	}, identity.Config{ConsoleURL: cfg.ConsoleURL})
	if err != nil {
		return nil, fmt.Errorf("app: identity: %w", err)
	}
	auth, err := rpc.NewServiceToken(rpc.ConsoleService, cfg.ConsoleToken)
	if err != nil {
		return nil, fmt.Errorf("CONCORD_CONSOLE_TOKEN: %w", err)
	}
	services.ConsoleAuthenticator = auth
	services.Sessions = usableOrganizationSessions{sessions: svc, orgs: drivers.Stores.Organizations}
	services.Identity = rpc.NewConsoleHandler(svc, log)
	return svc, nil
}

// usableOrganizationSessions resolves console sessions for the REST API and,
// like a key, refuses an organization that is suspended or has a pending
// deletion (ErrUnauthenticated, so a locked organization is not told apart
// from a session that does not work).
type usableOrganizationSessions struct {
	sessions rpc.SessionAuthenticator
	orgs     organizationLookup
}

// organizationLookup is the part of ports.OrganizationStore sessions need.
type organizationLookup interface {
	GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
}

var _ rpc.SessionAuthenticator = usableOrganizationSessions{}

// SessionPrincipal implements rpc.SessionAuthenticator.
func (u usableOrganizationSessions) SessionPrincipal(ctx context.Context, token string, org model.OrgID) (model.Principal, error) {
	principal, err := u.sessions.SessionPrincipal(ctx, token, org)
	if err != nil {
		return model.Principal{}, fmt.Errorf("session principal: %w", err)
	}
	organization, err := u.orgs.GetOrganization(ctx, principal.OrgID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return model.Principal{}, model.ErrUnauthenticated
	case err != nil:
		return model.Principal{}, fmt.Errorf("session organization: %w", model.ErrUnavailable)
	case organization.Locked():
		return model.Principal{}, model.ErrUnauthenticated
	}
	return principal, nil
}
