package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/billingexport"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	dispatchnats "github.com/meghrazchi/concord/internal/core/dispatch/nats"
	"github.com/meghrazchi/concord/internal/core/dkim"
	"github.com/meghrazchi/concord/internal/core/dnsprovider"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/oauth"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/outbox"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ratelimit"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/retention"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/suppression"
	"github.com/meghrazchi/concord/internal/core/template"
	"github.com/meghrazchi/concord/internal/core/tenancy"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/transport"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	smtptransport "github.com/meghrazchi/concord/internal/core/transport/smtp"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	metering "github.com/meghrazchi/concord/internal/core/usage"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/core/webhookhttp"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// Core is the wired Mail Core: its use cases, the RPC mux, the outbox relay
// (nil when dispatch is disabled), the webhook dispatcher (nil when
// envelope encryption is disabled) and the DNS reconciler (nil when
// CONCORD_DNS_RECONCILE is false).
type Core struct {
	// Handler serves every ConnectRPC service.
	Handler http.Handler
	// Credentials authenticates keys and issues credentials.
	Credentials *credential.Service
	// Domains manages sending domains.
	Domains *domain.Service
	// Relay drains the outbox (delivering inline or publishing to NATS);
	// nil when CONCORD_DISPATCH_DRIVER is empty.
	Relay *outbox.Relay
	// Webhooks delivers customer webhooks; nil when CONCORD_KEYS_DRIVER is
	// empty (signing secrets are sealed) or the resolver cannot resolve
	// hosts.
	Webhooks *webhook.Dispatcher
	// Reconciler is the DNS drift loop; nil when CONCORD_DNS_RECONCILE is
	// false.
	Reconciler *domain.Reconciler
	// Usage reads the usage record (GetUsage, and the day and
	// month-to-date totals for the quota gate).
	Usage *metering.Service
	// Plans is the catalog of plans (internal/core/plan) the settings
	// catalog, GetPlanLimits and SetOrganizationPlan read.
	Plans *plan.Catalog
	// Settings is the settings catalog (ADR-032): the quota and MCP budget
	// gates read their limits through it, and SettingsService and the
	// settings RPCs of AdminService serve it.
	Settings *settings.Service
	// BillingExporter reports closed usage days to the billing provider; nil
	// when CONCORD_BILLING_DRIVER is empty. Start runs it.
	BillingExporter *billingexport.Exporter
	// BillingAccount runs the payment grace and the hosted billing pages and
	// handles the provider's webhooks; nil when CONCORD_BILLING_DRIVER is
	// empty.
	BillingAccount *billingaccount.Service
	// Credits is the credit ledger service (staff gifts and reversals,
	// purchases, expiry, the consistency check); nil when the settings
	// catalog is not wired.
	Credits *credits.Service
	// planEvents publishes plan changes as webhooks; nil when webhooks are off.
	planEvents ports.PlanEvents
	// billingProvider is the billing driver (nil when billing is off).
	billingProvider billing.Provider
	// billingCloser closes the billing driver (the file driver holds a file).
	billingCloser io.Closer
	// Aggregator rolls the message ledger up into the usage record; nil
	// when CONCORD_USAGE_AGGREGATOR is false.
	Aggregator *metering.Aggregator
	// Purger deletes message bodies whose retention has passed; nil when
	// CONCORD_BODY_PURGE is false.
	Purger *retention.Purger
	// Rotator rotates DKIM keys; nil when CONCORD_DKIM_ROTATION is false or
	// no key manager is configured.
	Rotator *domain.Rotator
	// Reputation runs the circuit breakers and the volume anomaly
	// detector.
	Reputation *reputation.Service
	// Warmup enforces and advances the egress IP warmup.
	Warmup *reputation.Warmup
	// Feedback ingests and summarizes DMARC and TLS reports.
	Feedback *feedback.Service
	// FeedbackPurger deletes reports after 13 months; nil when
	// CONCORD_FEEDBACK_PURGE is false.
	FeedbackPurger *feedback.Purger
	// Watchdog checks the egress IPs against DNS blocklists; nil when
	// CONCORD_DNSBL_ZONES is empty.
	Watchdog *reputation.Watchdog
	// queue provisions the queue's streams (nats dispatch); nil otherwise.
	queue interface {
		Run(ctx context.Context) error
	}
	// bootstrap carries what tenancy.Bootstrap needs.
	bootstrap tenancy.Deps
	// identity is the console identity use case; nil when the console is
	// off. Stop waits for its background steps (mail of sign-up, resend
	// and reset).
	identity *identity.Service
	// OAuth is the OAuth authorization server; nil when OAuth is off.
	// Start runs its purge job.
	OAuth *oauth.Service
	// Contacts is the contact book use case; nil without a blob store.
	Contacts *contact.Service
	// ContactImports runs queued contact imports; Start runs it.
	ContactImports *contact.Runner
	// OrgPurger removes organizations after their deletion grace period; nil
	// when CONCORD_ORG_PURGE is off. Start runs it.
	OrgPurger *organization.Purger
}

// Wire builds the use cases over d and mounts the RPC services. It never
// starts goroutines; Core.Start runs the relay, the webhook dispatcher, the
// reconciler, the usage aggregator and the body purge job.
//
// When webhooks are enabled, the stores and transactor are wrapped by the
// webhook fan-out first, so every message event any use case records
// enqueues its webhook deliveries in the same transaction.
func Wire(cfg Config, drivers Drivers, log *slog.Logger) (*Core, error) {
	clk := clock.Real{}
	ids := idgen.New(clk)
	hosts, domainEvents, fanout := wrapWebhooks(&drivers, ids, clk)
	webhooksOn := fanout != nil
	stores := drivers.Stores

	auditSvc, err := audit.NewService(audit.Deps{Tx: drivers.Tx, Idempotency: stores.Idempotency, IDs: ids, Clock: clk})
	if err != nil {
		return nil, fmt.Errorf("app: audit: %w", err)
	}
	rec := auditSvc.Recorder()
	creds, err := credential.New(credential.Deps{
		Credentials: stores.Credentials, Organizations: stores.Organizations, Domains: stores.Domains, Idempotency: stores.Idempotency,
		Tx: drivers.Tx, Keys: drivers.Keys, IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Invalidations: drivers.Invalidations, Meter: drivers.Meter,
	})
	if err != nil {
		return nil, fmt.Errorf("app: credentials: %w", err)
	}
	core := &Core{Credentials: creds, planEvents: planEvents(fanout)}
	sups, tokens, certs, err := core.buildDomainServices(cfg, drivers, ids, clk, rec, log, domainEvents, creds)
	if err != nil {
		return nil, err
	}
	pol, err := core.buildPolicy(cfg, drivers, reputationEvents(fanout), ids, clk, log)
	if err != nil {
		return nil, err
	}
	engine, limiter, unsubHeaders, unsubCodec := pol.engine, pol.limiter, pol.unsubHeaders, pol.unsubCodec

	if err := core.addLoops(cfg, drivers, clk, log); err != nil {
		return nil, err
	}
	var hooks *webhook.Service
	if webhooksOn {
		if hooks, core.Webhooks, err = buildWebhooks(cfg, drivers, hosts, ids, clk, rec, log); err != nil {
			return nil, err
		}
	}
	dnsProviders, err := core.addDNSAutomation(cfg, drivers, ids, clk, rec, log)
	if err != nil {
		return nil, err
	}
	rewriter, trackingSvc, err := buildTracking(cfg, drivers, ids, clk, log)
	if err != nil {
		return nil, err
	}
	notify, deliverer, err := core.addRelay(cfg, drivers, ids, clk, log, unsubHeaders, rewriter)
	if err != nil {
		return nil, err
	}

	msgs, templates, err := buildMessages(cfg, drivers, ids, clk, rec, engine, notify, log)
	if err != nil {
		return nil, err
	}

	services := rpc.Services{
		Authenticator: creds,
		Credentials:   rpc.NewCredentialHandler(creds, log),
		Domains:       rpc.NewDomainHandler(core.Domains, log),
		Suppressions:  rpc.NewSuppressionHandler(sups, log),
		Audit:         rpc.NewAuditHandler(auditSvc, log),
		Messages:      rpc.NewMessageHandler(msgs, log),
		Usage:         rpc.NewUsageHandler(core.Usage, log),
		Reputation:    rpc.NewReputationHandler(core.Reputation, log),
		Templates:     rpc.NewTemplateHandler(templates, log),
		Settings:      rpc.NewSettingsHandler(core.Settings, log),
	}
	addOptionalHandlers(&services, hooks, dnsProviders, log)
	if err := core.addAccountServices(cfg, drivers, &services, accountDeps{
		msgs: msgs, templates: templates, tokens: tokens, hosts: hosts, limiter: limiter, creds: creds, ids: ids, clk: clk, rec: rec, log: log,
	}); err != nil {
		return nil, err
	}
	if err := core.addContactsAndEdge(cfg, &services, drivers, core.Domains, certs, unsubCodec, trackingSvc, msgs, limiter, ids, clk, rec, log); err != nil {
		return nil, err
	}
	if core.Handler, err = mountServices(cfg, services, deliverer, drivers, core.Reputation, clk, log); err != nil {
		return nil, err
	}
	core.bootstrap = tenancy.Deps{
		Organizations: stores.Organizations, Credentials: stores.Credentials, Domains: stores.Domains,
		Tx: drivers.Tx, IDs: ids, Clock: clk, Issuer: creds, Provisioner: core.Domains, Audit: rec,
	}
	return core, nil
}

// accountDeps are the collaborators the inbound, console and organization
// services share.
type accountDeps struct {
	msgs      *message.Service
	templates *template.Service
	tokens    *feedback.Tokens
	hosts     ports.HostResolver
	limiter   ports.RateLimiter
	creds     *credential.Service
	ids       ports.IDGenerator
	clk       clock.Clock
	rec       *audit.Recorder
	log       *slog.Logger
}

// addAccountServices mounts the inbound, console and organization services.
func (c *Core) addAccountServices(cfg Config, d Drivers, services *rpc.Services, deps accountDeps) error {
	if err := c.addInbound(cfg, d, services, deps.msgs, deps.tokens, deps.hosts, deps.limiter, deps.ids, deps.clk, deps.rec, deps.log); err != nil {
		return err
	}
	if err := c.addConsoleServices(cfg, d, services, deps.msgs, deps.limiter, deps.ids, deps.clk, deps.rec, deps.log); err != nil {
		return err
	}
	if err := addSchedules(cfg, d, services, deps.msgs, deps.templates, deps.ids, deps.clk, deps.rec, deps.log); err != nil {
		return err
	}
	return c.addOrganization(cfg, d, services, deps.creds, deps.clk, deps.rec, deps.log)
}

// addConsoleServices serves the console-only IdentityService and, when
// OAuth is enabled, OAuthService (whose consent runs in console sessions).
func (c *Core) addConsoleServices(cfg Config, d Drivers, services *rpc.Services, msgs sender, limiter ports.RateLimiter,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	var err error
	if c.identity, err = addIdentityService(cfg, d, services, msgs, limiter, ids, clk, rec, log, c.Plans, c.provisionBillingCustomer); err != nil {
		return err
	}
	c.OAuth, err = addOAuthService(cfg, d, services, c.identity, limiter, ids, clk, rec, log)
	return err
}

// provisionBillingCustomer creates the billing customer of a new
// organization. The billing account service is wired after identity, so it is
// looked up at call time; without billing there is nothing to do.
func (c *Core) provisionBillingCustomer(ctx context.Context, orgID model.OrgID) error {
	if c.BillingAccount == nil {
		return nil
	}
	return c.BillingAccount.ProvisionCustomer(ctx, orgID) //nolint:wrapcheck // already names the step
}

// policyParts is the policy engine and what it is built from.
type policyParts struct {
	engine  *policy.Engine
	limiter *ratelimit.Instrumented
	// unsubHeaders and unsubCodec are nil unless the one-click unsubscribe
	// variables are set.
	unsubHeaders *unsubscribe.Headers
	unsubCodec   *unsubscribe.Codec
}

// buildPolicy builds the instrumented rate limiter, the one-click
// unsubscribe headers, the reputation protection (c.Reputation and
// c.Warmup; breaker transitions are audited and, with webhooks on,
// published as sending.paused and sending.resumed) and the policy engine
// that enforces them. Marketing mail without List-Unsubscribe passes only
// when the platform adds the headers.
func (c *Core) buildPolicy(cfg Config, drivers Drivers, events ports.ReputationEvents, ids ports.IDGenerator,
	clk clock.Clock, log *slog.Logger,
) (policyParts, error) {
	var parts policyParts
	var err error
	if parts.unsubHeaders, parts.unsubCodec, err = cfg.unsubscribeHeaders(); err != nil {
		return parts, err
	}
	if parts.limiter, err = ratelimit.Instrument(drivers.RateLimiter, cfg.RateLimitDriver, drivers.Meter); err != nil {
		return parts, fmt.Errorf("app: rate limiter: %w", err)
	}
	if c.Reputation, c.Warmup, err = buildReputation(cfg, drivers, events, ids, clk, log); err != nil {
		return parts, err
	}
	s := drivers.Stores
	parts.engine, err = policy.New(policy.Deps{
		Organizations: s.Organizations, Domains: s.Domains, Suppressions: s.Suppressions,
		Limiter: parts.limiter, Scanner: drivers.Scanner, Reputation: c.Reputation, Warmup: c.Warmup, Meter: drivers.Meter,
		ContentScorer: drivers.ContentScorer, Aliases: s.Inbox, Settings: c.Settings,
	}, policy.Config{
		OrgHourlyLimit: cfg.OrgHourlyLimit, MCPHourlyBudget: cfg.MCPHourlyBudget, ProbationDailyCap: cfg.ProbationDailyCap,
		PlatformUnsubscribe: parts.unsubHeaders != nil, HalfOpenHourlyLimit: c.Reputation.Config().HalfOpenHourlyLimit,
		Content: cfg.contentConfig(),
	}, clk)
	if err != nil {
		return parts, fmt.Errorf("app: policy: %w", err)
	}
	return parts, nil
}

// addLoops wires the DNS reconciler (when CONCORD_DNS_RECONCILE is set),
// the usage read side, the usage aggregator (when
// CONCORD_USAGE_AGGREGATOR is set) and the body purge job (when
// CONCORD_BODY_PURGE is set). c.Domains must be wired.
func (c *Core) addLoops(cfg Config, drivers Drivers, clk clock.Clock, log *slog.Logger) error {
	var err error
	if cfg.DNSReconcile {
		if c.Reconciler, err = c.Domains.NewReconciler(cfg.reconcileConfig()); err != nil {
			return fmt.Errorf("app: dns reconciler: %w", err)
		}
	}
	if c.Usage, err = metering.New(metering.Deps{Usage: drivers.Stores.Usage, Clock: clk}); err != nil {
		return fmt.Errorf("app: usage: %w", err)
	}
	c.Usage.WithPlans(drivers.Stores.Organizations, c.Plans)
	var mailboxes metering.MailboxCounter
	if drivers.Stores.Inbox != nil { // never a typed nil in the interface
		mailboxes = drivers.Stores.Inbox
	}
	if c.Settings != nil {
		c.Usage.WithLimits(c.Settings, mailboxes)
	}
	if err := c.addBilling(cfg, drivers, clk, log); err != nil {
		return err
	}
	if cfg.UsageAggregator {
		c.Aggregator, err = metering.NewAggregator(metering.AggregatorDeps{
			Usage: drivers.Stores.Usage, Clock: clk, Logger: log, Meter: drivers.Meter,
		}, cfg.aggregatorConfig())
		if err != nil {
			return fmt.Errorf("app: usage aggregator: %w", err)
		}
	}
	return c.addPurger(cfg, drivers, clk, log)
}

// addPurger wires the message body purge job (when CONCORD_BODY_PURGE is
// set).
func (c *Core) addPurger(cfg Config, d Drivers, clk clock.Clock, log *slog.Logger) error {
	if !cfg.BodyPurge {
		return nil
	}
	var err error
	c.Purger, err = retention.New(retention.Deps{
		Retention: d.Stores.Retention, Blobs: d.Blobs, Clock: clk, Logger: log, Meter: d.Meter,
	}, cfg.purgeConfig())
	if err != nil {
		return fmt.Errorf("app: body purge: %w", err)
	}
	return nil
}

// addDNSAutomation wires the DNS provider service (nil when disabled) and
// the DKIM rotator, which publishes through it. c.Domains must be wired.
func (c *Core) addDNSAutomation(cfg Config, d Drivers, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger) (*dnsprovider.Service, error) {
	dnsProviders, err := buildDNSProviderService(cfg, d, c.Domains, ids, clk, rec, log)
	if err != nil {
		return nil, err
	}
	if err := c.addRotator(cfg, d, dnsProviders); err != nil {
		return nil, err
	}
	return dnsProviders, nil
}

// addRotator wires the DKIM rotator when CONCORD_DKIM_ROTATION is set and a
// key manager is configured (without one no domain has keys). It publishes
// through the DNS provider service when that is enabled (nil otherwise).
func (c *Core) addRotator(cfg Config, d Drivers, dnsProviders *dnsprovider.Service) error {
	if !cfg.DKIMRotation || d.Keys == nil {
		return nil
	}
	var pub domain.DNSPublisher
	if dnsProviders != nil { // never a typed nil in the interface
		pub = dnsProviders
	}
	var err error
	if c.Rotator, err = c.Domains.NewRotator(cfg.rotationConfig(), pub); err != nil {
		return fmt.Errorf("app: dkim rotator: %w", err)
	}
	return nil
}

// addOptionalHandlers adds the handlers of the services that are enabled
// (non-nil).
func addOptionalHandlers(services *rpc.Services, hooks *webhook.Service, dnsProviders *dnsprovider.Service, log *slog.Logger) {
	if hooks != nil {
		services.Webhooks = rpc.NewWebhookHandler(hooks, log)
	}
	if dnsProviders != nil {
		services.DNSProviders = rpc.NewDNSProviderHandler(dnsProviders, log)
	}
}

// mountServices adds the service-only RPCs to services and mounts them all.
func mountServices(cfg Config, services rpc.Services, deliverer *delivery.Dispatcher, d Drivers,
	rep deliveryresult.Observer, clk clock.Clock, log *slog.Logger,
) (http.Handler, error) {
	if err := addServiceRPCs(cfg, &services, deliverer, d, rep, clk, log); err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	var opts []connect.HandlerOption
	if len(d.RPCInterceptors) > 0 {
		opts = append(opts, connect.WithInterceptors(d.RPCInterceptors...))
	}
	if err := rpc.Mount(mux, services, opts...); err != nil {
		return nil, fmt.Errorf("app: mount: %w", err)
	}
	return mux, nil
}

// addRelay builds the outbox relay and the core delivery path when dispatch
// is enabled, and returns the function that wakes the background workers
// after a message is accepted (its queued event may have enqueued webhook
// deliveries) and the delivery dispatcher (nil when dispatch is disabled).
//
// inline: the relay delivers each entry itself. nats: the relay publishes
// each entry to JetStream (falling back to retries while NATS cannot
// acknowledge) and concord-worker delivers it through DeliveryService.
func (c *Core) addRelay(cfg Config, drivers Drivers, ids ports.IDGenerator, clk clock.Clock, log *slog.Logger,
	unsub *unsubscribe.Headers, rewriter *tracking.Rewriter,
) (func(), *delivery.Dispatcher, error) {
	var wakers []func()
	var deliverer *delivery.Dispatcher
	if cfg.DispatchDriver == dispatchInline || cfg.DispatchDriver == dispatchnats.Name {
		var err error
		if deliverer, err = buildDelivery(cfg, drivers, ids, clk, log, unsub, rewriter); err != nil {
			return nil, nil, err
		}
		var target ports.Dispatcher = deliverer
		relayCfg := outbox.Config{}
		if cfg.DispatchDriver == dispatchnats.Name {
			if drivers.Dispatcher == nil {
				return nil, nil, errors.New("app: CONCORD_DISPATCH_DRIVER=nats: the NATS dispatcher was not built")
			}
			target = drivers.Dispatcher
			// A publish fails only while NATS is unreachable: keep retrying
			// for about two days (backoff capped at one hour) before the
			// pending recipients are bounced.
			relayCfg.MaxAttempts = natsRelayMaxAttempts
			if q, ok := drivers.Dispatcher.(interface {
				Run(ctx context.Context) error
			}); ok {
				c.queue = q
			}
		}
		relay, err := outbox.New(outbox.Deps{
			Outbox: drivers.Stores.Outbox, Transactor: drivers.Tx, Dispatcher: target, IDs: ids, Clock: clk, Logger: log, Meter: drivers.Meter,
		}, relayCfg)
		if err != nil {
			return nil, nil, fmt.Errorf("app: outbox: %w", err)
		}
		c.Relay = relay
		wakers = append(wakers, relay.Wake)
	}
	if c.Webhooks != nil {
		wakers = append(wakers, c.Webhooks.Wake)
	}
	return func() {
		for _, w := range wakers {
			w()
		}
	}, deliverer, nil
}

// addServiceRPCs serves the service-only RPCs, authenticated by
// CONCORD_WORKER_TOKEN: DeliveryService under nats dispatch, and
// DeliveryEventService when CONCORD_VERP_SECRETS is configured too.
func addServiceRPCs(cfg Config, services *rpc.Services, deliverer *delivery.Dispatcher, drivers Drivers,
	rep deliveryresult.Observer, clk clock.Clock, log *slog.Logger,
) error {
	if cfg.WorkerToken == "" {
		if cfg.DispatchDriver == dispatchnats.Name {
			return errors.New("CONCORD_WORKER_TOKEN: is required when CONCORD_DISPATCH_DRIVER=nats")
		}
		return nil
	}
	auth, err := rpc.NewServiceToken(rpc.WorkerService, cfg.WorkerToken)
	if err != nil {
		return fmt.Errorf("CONCORD_WORKER_TOKEN: %w", err)
	}
	services.ServiceAuthenticator = auth
	if cfg.DispatchDriver == dispatchnats.Name {
		if deliverer == nil {
			return errors.New("app: CONCORD_DISPATCH_DRIVER=nats: the delivery path was not built")
		}
		services.Delivery = rpc.NewDeliveryHandler(deliveryAdapter{deliverer}, log)
	}
	return addDeliveryEvents(services, cfg, drivers, rep, clk, log)
}

// natsRelayMaxAttempts bounds the publish attempts of one outbox entry
// under nats dispatch.
const natsRelayMaxAttempts = 54

// deliveryAdapter adapts the delivery dispatcher to rpc.DeliveryUseCase.
type deliveryAdapter struct {
	d *delivery.Dispatcher
}

// Deliver implements rpc.DeliveryUseCase.
func (a deliveryAdapter) Deliver(ctx context.Context, orgID model.OrgID, id model.MessageID, at rpc.DeliveryAttempt) (rpc.DeliveryResult, error) {
	r, err := a.d.Deliver(ctx, orgID, id, delivery.Attempt{Number: at.Number, Final: at.Final})
	if err != nil {
		return rpc.DeliveryResult{}, fmt.Errorf("app: deliver: %w", err)
	}
	return rpc.DeliveryResult{
		Sent: r.Sent, Delivered: r.Delivered, Deferred: r.Deferred, Bounced: r.Bounced, Complained: r.Complained,
		Retry: r.Retry, GaveUp: r.GaveUp,
	}, nil
}

// buildWebhooks wires customer webhooks: the endpoint use cases and the
// dispatcher, whose SSRF-safe poster enforces the same address policy as
// endpoint creation on every connection.
func buildWebhooks(cfg Config, drivers Drivers, hosts ports.HostResolver, ids ports.IDGenerator, clk clock.Clock,
	rec *audit.Recorder, log *slog.Logger,
) (*webhook.Service, *webhook.Dispatcher, error) {
	urls := webhook.URLPolicy{AllowInsecure: cfg.WebhookAllowInsecure}
	disp, err := webhook.NewDispatcher(webhook.DispatcherDeps{
		Webhooks: drivers.Stores.Webhooks, Keys: drivers.Keys, Clock: clk, Logger: log,
		Poster: webhookhttp.New(webhookhttp.Config{Policy: urls.Addresses(), AllowHTTP: cfg.WebhookAllowInsecure}),
	}, webhook.DispatcherConfig{})
	if err != nil {
		return nil, nil, fmt.Errorf("app: webhook dispatcher: %w", err)
	}
	svc, err := webhook.New(webhook.Deps{
		Webhooks: drivers.Stores.Webhooks, Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency, Keys: drivers.Keys, Resolver: hosts,
		IDs: ids, Clock: clk, Audit: rec, Policy: urls, Notify: disp.Wake,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: webhooks: %w", err)
	}
	return svc, disp, nil
}

// buildDelivery wires the core delivery path shared by inline and nats
// dispatch: it DKIM-signs each message and hands it to the transport
// (SMTP to CONCORD_RELAY_ADDR, or KumoMTA's injection API).
func buildDelivery(cfg Config, drivers Drivers, ids ports.IDGenerator, clk clock.Clock, log *slog.Logger,
	unsub *unsubscribe.Headers, rewriter *tracking.Rewriter,
) (*delivery.Dispatcher, error) {
	if drivers.Keys == nil {
		return nil, fmt.Errorf("CONCORD_DISPATCH_DRIVER=%s: CONCORD_KEYS_DRIVER is required (DKIM keys are sealed)", cfg.DispatchDriver)
	}
	next, err := buildTransport(cfg)
	if err != nil {
		return nil, err
	}
	s := drivers.Stores
	disp, err := delivery.New(delivery.Deps{
		Messages: s.Messages, Domains: s.Domains, Credentials: s.Credentials, Suppressions: s.Suppressions,
		Organizations: s.Organizations, Contacts: s.Contacts,
		Blobs: drivers.Blobs, Signer: dkim.NewSigner(s.Domains, drivers.Keys), Transport: next,
		IDs: ids, Clock: clk, Logger: log, MaxMessageBytes: cfg.MaxMessageBytes,
		AllowUnsigned: cfg.Env != config.EnvProd, Unsubscribe: unsub, Tracking: rewriter, Meter: drivers.Meter,
	})
	if err != nil {
		return nil, fmt.Errorf("app: delivery: %w", err)
	}
	return disp, nil
}

// addDeliveryEvents serves DeliveryEventService when CONCORD_VERP_SECRETS
// is configured (the caller set the service authenticator): KumoMTA's
// results, relayed by concord-worker, become message events (and, through
// the fan-out, webhooks) and suppressions, and their outcomes feed the
// reputation windows (rep).
func addDeliveryEvents(services *rpc.Services, cfg Config, drivers Drivers, rep deliveryresult.Observer,
	clk clock.Clock, log *slog.Logger,
) error {
	if strings.TrimSpace(cfg.VERPSecrets) == "" {
		return nil
	}
	codec, err := verp.ParseSecrets(cfg.VERPSecrets)
	if err != nil {
		return fmt.Errorf("CONCORD_VERP_SECRETS: %w", err)
	}
	results, err := deliveryresult.New(deliveryresult.Deps{
		Tx: drivers.Tx, Suppressions: drivers.Stores.Suppressions, Codec: codec, Clock: clk, Logger: log, Meter: drivers.Meter,
		Observer: rep,
	})
	if err != nil {
		return fmt.Errorf("app: delivery results: %w", err)
	}
	services.DeliveryEvents = rpc.NewDeliveryEventHandler(results, log)
	return nil
}

// buildTransport selects the core's next hop under inline or nats dispatch
// (CONCORD_TRANSPORT_DRIVER).
func buildTransport(cfg Config) (transport.Transport, error) {
	if cfg.TransportDriver == kumomta.Name {
		return cfg.kumoInjector()
	}
	relay, err := smtptransport.New(smtptransport.Config{
		Addr: cfg.RelayAddr, TLS: smtptransport.TLSMode(cfg.RelayTLS),
		Username: cfg.RelayUsername, Password: cfg.RelayPassword,
		AllowInsecureAuth: cfg.Env != config.EnvProd, HelloName: cfg.RelayHelloName,
	})
	if err != nil {
		return nil, fmt.Errorf("CONCORD_RELAY_*: %w", err)
	}
	return relay, nil
}

// wrapWebhooks enables webhooks when the drivers can seal signing secrets
// and resolve hosts: it wraps d's stores and transactor in the fan-out and
// returns the domain events adapter and the fan-out. Otherwise d is
// unchanged, the fan-out is nil and domain and breaker transitions are only
// audited.
func wrapWebhooks(d *Drivers, ids ports.IDGenerator, clk ports.Clock) (ports.HostResolver, ports.DomainEvents, *webhook.Fanout) {
	hosts, resolvesHosts := d.Resolver.(ports.HostResolver)
	if d.Keys == nil || !resolvesHosts {
		return nil, domain.NoEvents{}, nil
	}
	fanout := webhook.NewFanout(ids, clk)
	d.Stores, d.Tx = fanout.Wrap(d.Stores, d.Tx)
	return hosts, webhook.DomainEvents{Fanout: fanout}, fanout
}

// planEvents returns the plan.changed publisher, or nil without webhooks.
func planEvents(fanout *webhook.Fanout) ports.PlanEvents {
	if fanout == nil {
		return nil
	}
	return webhook.PlanEvents{Fanout: fanout}
}

// Start runs the relay, the webhook dispatcher, the reconciler and the
// usage aggregator (those that are wired) until the returned stop function
// is called; stop waits for them to return. They outlive parent's cancellation; only stop ends them.
func (c *Core) Start(parent context.Context, log *slog.Logger) (stop func(context.Context) error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	var wg sync.WaitGroup
	for _, l := range c.loops() {
		wg.Go(func() {
			if err := l.run(ctx); err != nil {
				log.ErrorContext(ctx, "background loop stopped", "loop", l.name, "error", err)
			}
		})
	}
	return func(ctx context.Context) error {
		cancel()
		wg.Wait()
		closeErr := c.closeBilling()
		if c.identity != nil {
			return errors.Join(closeErr, c.identity.Close(ctx))
		}
		return closeErr
	}
}

// loop is one background loop Start runs.
type loop struct {
	name string
	run  func(context.Context) error
}

// loops lists the background loops that are wired, in start order.
func (c *Core) loops() []loop {
	var wired []loop
	if c.Credentials != nil {
		wired = append(wired, loop{"credential invalidation", c.Credentials.RunInvalidation})
	}
	if c.queue != nil {
		wired = append(wired, loop{"queue provisioning", c.queue.Run})
	}
	if c.Relay != nil {
		wired = append(wired, loop{"outbox relay", c.Relay.Run})
	}
	if c.Webhooks != nil {
		wired = append(wired, loop{"webhook dispatcher", c.Webhooks.Run})
	}
	if c.Reconciler != nil {
		wired = append(wired, loop{"dns reconciler", c.Reconciler.Run})
	}
	wired = append(wired, c.meteringLoops()...)
	if c.Rotator != nil {
		wired = append(wired, loop{"dkim rotator", c.Rotator.Run})
	}
	if c.Reputation != nil {
		wired = append(wired, loop{"reputation", c.runReputation})
	}
	if c.OAuth != nil {
		wired = append(wired, loop{"oauth invalidation", c.OAuth.RunInvalidation}, loop{"oauth purge", c.OAuth.Run})
	}
	if c.FeedbackPurger != nil {
		wired = append(wired, loop{"feedback purge", c.FeedbackPurger.Run})
	}
	if c.ContactImports != nil {
		wired = append(wired, loop{"contact import", c.ContactImports.Run})
	}
	if c.OrgPurger != nil {
		wired = append(wired, loop{"organization purge", c.OrgPurger.Run})
	}
	if c.Watchdog != nil {
		wired = append(wired, loop{"dnsbl watchdog", c.Watchdog.Run})
	}
	return wired
}

// meteringLoops lists the usage aggregator, the billing export and the body
// purge, whichever are wired.
func (c *Core) meteringLoops() []loop {
	var wired []loop
	if c.Aggregator != nil {
		wired = append(wired, loop{"usage aggregator", c.Aggregator.Run})
	}
	if c.BillingExporter != nil {
		wired = append(wired, loop{"billing export", c.BillingExporter.Run})
	}
	if c.BillingAccount != nil {
		wired = append(wired, loop{"billing payment grace", c.BillingAccount.Run})
	}
	if c.Credits != nil {
		wired = append(wired, loop{"credit ledger", c.Credits.Run})
	}
	if c.Purger != nil {
		wired = append(wired, loop{"body purge", c.Purger.Run})
	}
	return wired
}

// ErrSeedInProd is returned when a dev seed is configured with CONCORD_ENV=prod.
var ErrSeedInProd = errors.New("CONCORD_DEV_SEED_KEY is not allowed when CONCORD_ENV=prod")

// Seed applies the development seed (CONCORD_DEV_SEED_KEY and
// CONCORD_DEV_SEED_DOMAIN): an organization "dev" whose live key is the
// preset key, with the seed domain already active. It is idempotent.
func (c *Core) Seed(ctx context.Context, cfg Config, log *slog.Logger) error {
	if cfg.DevSeedKey == "" {
		return nil
	}
	if cfg.Env == config.EnvProd {
		return ErrSeedInProd
	}
	key, err := authn.Parse(cfg.DevSeedKey)
	if err != nil {
		return fmt.Errorf("CONCORD_DEV_SEED_KEY: %w", err)
	}
	res, err := tenancy.Bootstrap(ctx, c.bootstrap, tenancy.BootstrapInput{
		Slug: "dev", Name: "Development", Key: &key, ActiveDomain: cfg.DevSeedDomain,
	})
	if err != nil {
		return fmt.Errorf("app: dev seed: %w", err)
	}
	log.InfoContext(ctx, "dev seed applied", "org_id", res.Organization.ID, "credential_id", res.Credential.ID,
		"key_prefix", key.Prefix(), "existing", res.Existing)
	if cfg.DevSeedDomain != "" && cfg.DNSReconcile {
		log.WarnContext(ctx, "the DNS reconciler checks the seed domain; set CONCORD_DNS_RECONCILE=false unless its records resolve")
	}
	return nil
}

// Bootstrap creates an organization with a full-scope live key and returns
// the result, whose Secret is shown once (concord-core bootstrap).
func (c *Core) Bootstrap(ctx context.Context, in tenancy.BootstrapInput) (tenancy.BootstrapResult, error) {
	res, err := tenancy.Bootstrap(ctx, c.bootstrap, in)
	if err != nil {
		return tenancy.BootstrapResult{}, fmt.Errorf("app: bootstrap: %w", err)
	}
	return res, nil
}

// buildDomainServices builds the plan catalog and the settings service, which
// the domain service reads domains.inherit_parent_ownership from, then the
// domain service itself (c.Domains) and the suppression service.
func (c *Core) buildDomainServices(cfg Config, drivers Drivers, ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
	events ports.DomainEvents, creds domain.CredentialInvalidator,
) (sups *suppression.Service, tokens *feedback.Tokens, certs *certificate.Service, err error) {
	if c.Plans, err = plan.Default(); err != nil {
		return nil, nil, nil, fmt.Errorf("app: plans: %w", err)
	}
	if c.Settings, err = buildSettings(cfg, drivers, c.Plans, clk, rec, log); err != nil {
		return nil, nil, nil, err
	}
	c.Domains, sups, tokens, certs, err = buildDomains(cfg, drivers, ids, clk, rec, log, events, creds, c.Settings)
	return sups, tokens, certs, err
}

// buildDomains builds the domain service (its DNS plans naming each
// domain's own report addresses when CONCORD_REPORT_TOKEN_SECRETS is set)
// and the suppression service. tokens is nil without secrets.
func buildDomains(cfg Config, drivers Drivers, ids ports.IDGenerator, clk ports.Clock, rec *audit.Recorder, log *slog.Logger,
	events ports.DomainEvents, creds domain.CredentialInvalidator, catalog *settings.Service,
) (doms *domain.Service, sups *suppression.Service, tokens *feedback.Tokens, certs *certificate.Service, err error) {
	if tokens, err = cfg.reportTokens(); err != nil {
		return nil, nil, nil, nil, err
	}
	domCfg := domain.Config{
		SPFInclude: cfg.DNSSPFInclude, ReturnPathHost: cfg.DNSReturnPathHost, DMARCRUA: cfg.DNSDMARCRUA,
		TLSRPTRUA: cfg.DNSTLSRPTRUA, MXHosts: cfg.mxHosts(), MTASTSEnforceAfter: cfg.MTASTSEnforceAfter,
		AutoconfigHost: strings.TrimSpace(cfg.DNSAutoconfigHost), IMAPHost: strings.TrimSpace(cfg.DNSIMAPHost),
		POP3Host: strings.TrimSpace(cfg.DNSPOP3Host), SubmissionHost: strings.TrimSpace(cfg.DNSSubmissionHost),
		TrackingHost:  strings.TrimSpace(cfg.DNSTrackingHost),
		OwnershipZone: strings.TrimSpace(cfg.DNSOwnershipZone), OwnershipLossAfter: cfg.DNSOwnershipLossAfter,
	}
	if tokens != nil {
		domCfg.ReportAddresses = tokens
	}
	keyZone, dkZone, err := buildKeyZone(cfg, drivers, log)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	domCfg.DelegatedZone = dkZone
	stores := drivers.Stores
	if certs, err = buildCertificates(cfg, drivers, domCfg, clk, log); err != nil {
		return nil, nil, nil, nil, err
	}
	deps := domain.Deps{
		Credentials: creds, Domains: stores.Domains, Inbox: stores.Inbox, Tx: drivers.Tx, Idempotency: stores.Idempotency, Keys: drivers.Keys, Resolver: drivers.Resolver,
		IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Config: domCfg,
		// domain.verified and domain.dns_degraded webhooks when enabled.
		Events: events, Meter: drivers.Meter,
		Disputes: stores.Disputes,
	}
	if catalog != nil {
		deps.Settings = catalog // never a typed nil: the domain service checks the interface
	}
	if keyZone != nil {
		deps.KeyZone = keyZone // never a typed nil: domain.New checks the interface
	}
	if certs != nil {
		deps.Certificates = certs // never a typed nil: the domain service checks the interface
	}
	doms, err = domain.New(deps)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("app: domains: %w", err)
	}
	sups, err = suppression.New(suppression.Deps{
		Suppressions: stores.Suppressions, Tx: drivers.Tx, Idempotency: stores.Idempotency, IDs: ids, Clock: clk, Audit: rec,
	})
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("app: suppressions: %w", err)
	}
	return doms, sups, tokens, certs, nil
}
