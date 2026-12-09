package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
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
	"github.com/meghrazchi/concord/internal/core/outbox"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ratelimit"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/retention"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/suppression"
	"github.com/meghrazchi/concord/internal/core/tenancy"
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
}

// Wire builds the use cases over d and mounts the RPC services. It never
// starts goroutines; Core.Start runs the relay, the webhook dispatcher, the
// reconciler, the usage aggregator and the body purge job.
//
// When webhooks are enabled, the stores and transactor are wrapped by the
// webhook fan-out first, so every message event any use case records
// enqueues its webhook deliveries in the same transaction.
func Wire(cfg Config, d Drivers, log *slog.Logger) (*Core, error) {
	clk := clock.Real{}
	ids := idgen.New(clk)
	hosts, domainEvents, fanout := wrapWebhooks(&d, ids, clk)
	webhooksOn := fanout != nil
	s := d.Stores

	auditSvc, err := audit.NewService(audit.Deps{Tx: d.Tx, Idempotency: s.Idempotency, IDs: ids, Clock: clk})
	if err != nil {
		return nil, fmt.Errorf("app: audit: %w", err)
	}
	rec := auditSvc.Recorder()
	creds, err := credential.New(credential.Deps{
		Credentials: s.Credentials, Domains: s.Domains, Idempotency: s.Idempotency,
		Tx: d.Tx, Keys: d.Keys, IDs: ids, Clock: clk, Audit: rec, Logger: log,
	})
	if err != nil {
		return nil, fmt.Errorf("app: credentials: %w", err)
	}
	doms, sups, tokens, err := buildDomains(cfg, d, ids, clk, rec, log, domainEvents)
	if err != nil {
		return nil, err
	}
	core := &Core{Credentials: creds, Domains: doms}
	pol, err := core.buildPolicy(cfg, d, reputationEvents(fanout), ids, clk, log)
	if err != nil {
		return nil, err
	}
	engine, limiter, unsubHeaders, unsubCodec := pol.engine, pol.limiter, pol.unsubHeaders, pol.unsubCodec

	if err := core.addLoops(cfg, d, clk, log); err != nil {
		return nil, err
	}
	var hooks *webhook.Service
	if webhooksOn {
		if hooks, core.Webhooks, err = buildWebhooks(cfg, d, hosts, ids, clk, rec, log); err != nil {
			return nil, err
		}
	}
	dnsProviders, err := core.addDNSAutomation(cfg, d, ids, clk, rec, log)
	if err != nil {
		return nil, err
	}
	notify, deliverer, err := core.addRelay(cfg, d, ids, clk, log, unsubHeaders)
	if err != nil {
		return nil, err
	}

	msgs, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: s.Messages, Idempotency: s.Idempotency,
		Transactor: d.Tx, Blobs: d.Blobs, Policy: engine, IDs: ids, Clock: clk, Logger: log,
		MaxMessageBytes: cfg.MaxMessageBytes, Notify: notify, Lint: engine,
	})
	if err != nil {
		return nil, fmt.Errorf("app: messages: %w", err)
	}

	services := rpc.Services{
		Authenticator: creds,
		Credentials:   rpc.NewCredentialHandler(creds, log),
		Domains:       rpc.NewDomainHandler(doms, log),
		Suppressions:  rpc.NewSuppressionHandler(sups, log),
		Audit:         rpc.NewAuditHandler(auditSvc, log),
		Messages:      rpc.NewMessageHandler(msgs, log),
		Usage:         rpc.NewUsageHandler(core.Usage, log),
		Reputation:    rpc.NewReputationHandler(core.Reputation, log),
	}
	addOptionalHandlers(&services, hooks, dnsProviders, log)
	if err := core.addInbound(cfg, d, &services, tokens, hosts, ids, clk, rec, log); err != nil {
		return nil, err
	}
	if err := core.addConsoleServices(cfg, d, &services, msgs, limiter, ids, clk, rec, log); err != nil {
		return nil, err
	}
	if err := addEdgeService(cfg, &services, d, doms, unsubCodec, ids, clk, rec, log); err != nil {
		return nil, err
	}
	if core.Handler, err = mountServices(cfg, services, deliverer, d, core.Reputation, clk, log); err != nil {
		return nil, err
	}
	core.bootstrap = tenancy.Deps{
		Organizations: s.Organizations, Credentials: s.Credentials, Domains: s.Domains,
		Tx: d.Tx, IDs: ids, Clock: clk, Issuer: creds, Provisioner: doms, Audit: rec,
	}
	return core, nil
}

// addConsoleServices serves the console-only IdentityService and, when
// OAuth is enabled, OAuthService (whose consent runs in console sessions).
func (c *Core) addConsoleServices(cfg Config, d Drivers, services *rpc.Services, msgs sender, limiter ports.RateLimiter,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	var err error
	if c.identity, err = addIdentityService(cfg, d, services, msgs, limiter, ids, clk, rec, log); err != nil {
		return err
	}
	c.OAuth, err = addOAuthService(cfg, d, services, c.identity, limiter, ids, clk, rec, log)
	return err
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
func (c *Core) buildPolicy(cfg Config, d Drivers, events ports.ReputationEvents, ids ports.IDGenerator,
	clk clock.Clock, log *slog.Logger,
) (policyParts, error) {
	var p policyParts
	var err error
	if p.unsubHeaders, p.unsubCodec, err = cfg.unsubscribeHeaders(); err != nil {
		return p, err
	}
	if p.limiter, err = ratelimit.Instrument(d.RateLimiter, cfg.RateLimitDriver, d.Meter); err != nil {
		return p, fmt.Errorf("app: rate limiter: %w", err)
	}
	if c.Reputation, c.Warmup, err = buildReputation(cfg, d, events, ids, clk, log); err != nil {
		return p, err
	}
	s := d.Stores
	p.engine, err = policy.New(policy.Deps{
		Organizations: s.Organizations, Domains: s.Domains, Suppressions: s.Suppressions,
		Limiter: p.limiter, Scanner: d.Scanner, Reputation: c.Reputation, Warmup: c.Warmup, Meter: d.Meter,
		ContentScorer: d.ContentScorer,
	}, policy.Config{
		OrgHourlyLimit: cfg.OrgHourlyLimit, MCPHourlyBudget: cfg.MCPHourlyBudget, ProbationDailyCap: cfg.ProbationDailyCap,
		PlatformUnsubscribe: p.unsubHeaders != nil, HalfOpenHourlyLimit: c.Reputation.Config().HalfOpenHourlyLimit,
		Content: cfg.contentConfig(),
	}, clk)
	if err != nil {
		return p, fmt.Errorf("app: policy: %w", err)
	}
	return p, nil
}

// addLoops wires the DNS reconciler (when CONCORD_DNS_RECONCILE is set),
// the usage read side, the usage aggregator (when
// CONCORD_USAGE_AGGREGATOR is set) and the body purge job (when
// CONCORD_BODY_PURGE is set). c.Domains must be wired.
func (c *Core) addLoops(cfg Config, d Drivers, clk clock.Clock, log *slog.Logger) error {
	var err error
	if cfg.DNSReconcile {
		if c.Reconciler, err = c.Domains.NewReconciler(cfg.reconcileConfig()); err != nil {
			return fmt.Errorf("app: dns reconciler: %w", err)
		}
	}
	if c.Usage, err = metering.New(metering.Deps{Usage: d.Stores.Usage, Clock: clk}); err != nil {
		return fmt.Errorf("app: usage: %w", err)
	}
	if cfg.UsageAggregator {
		c.Aggregator, err = metering.NewAggregator(metering.AggregatorDeps{
			Usage: d.Stores.Usage, Clock: clk, Logger: log, Meter: d.Meter,
		}, cfg.aggregatorConfig())
		if err != nil {
			return fmt.Errorf("app: usage aggregator: %w", err)
		}
	}
	return c.addPurger(cfg, d, clk, log)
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
func (c *Core) addRelay(cfg Config, d Drivers, ids ports.IDGenerator, clk clock.Clock, log *slog.Logger,
	unsub *unsubscribe.Headers,
) (func(), *delivery.Dispatcher, error) {
	var wakers []func()
	var deliverer *delivery.Dispatcher
	if cfg.DispatchDriver == dispatchInline || cfg.DispatchDriver == dispatchnats.Name {
		var err error
		if deliverer, err = buildDelivery(cfg, d, ids, clk, log, unsub); err != nil {
			return nil, nil, err
		}
		var target ports.Dispatcher = deliverer
		relayCfg := outbox.Config{}
		if cfg.DispatchDriver == dispatchnats.Name {
			if d.Dispatcher == nil {
				return nil, nil, errors.New("app: CONCORD_DISPATCH_DRIVER=nats: the NATS dispatcher was not built")
			}
			target = d.Dispatcher
			// A publish fails only while NATS is unreachable: keep retrying
			// for about two days (backoff capped at one hour) before the
			// pending recipients are bounced.
			relayCfg.MaxAttempts = natsRelayMaxAttempts
			if q, ok := d.Dispatcher.(interface {
				Run(ctx context.Context) error
			}); ok {
				c.queue = q
			}
		}
		relay, err := outbox.New(outbox.Deps{
			Outbox: d.Stores.Outbox, Transactor: d.Tx, Dispatcher: target, IDs: ids, Clock: clk, Logger: log, Meter: d.Meter,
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
func addServiceRPCs(cfg Config, services *rpc.Services, deliverer *delivery.Dispatcher, d Drivers,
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
	return addDeliveryEvents(services, cfg, d, rep, clk, log)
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
func buildWebhooks(cfg Config, d Drivers, hosts ports.HostResolver, ids ports.IDGenerator, clk clock.Clock,
	rec *audit.Recorder, log *slog.Logger,
) (*webhook.Service, *webhook.Dispatcher, error) {
	urls := webhook.URLPolicy{AllowInsecure: cfg.WebhookAllowInsecure}
	disp, err := webhook.NewDispatcher(webhook.DispatcherDeps{
		Webhooks: d.Stores.Webhooks, Keys: d.Keys, Clock: clk, Logger: log,
		Poster: webhookhttp.New(webhookhttp.Config{Policy: urls.Addresses(), AllowHTTP: cfg.WebhookAllowInsecure}),
	}, webhook.DispatcherConfig{})
	if err != nil {
		return nil, nil, fmt.Errorf("app: webhook dispatcher: %w", err)
	}
	svc, err := webhook.New(webhook.Deps{
		Webhooks: d.Stores.Webhooks, Tx: d.Tx, Idempotency: d.Stores.Idempotency, Keys: d.Keys, Resolver: hosts,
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
func buildDelivery(cfg Config, d Drivers, ids ports.IDGenerator, clk clock.Clock, log *slog.Logger,
	unsub *unsubscribe.Headers,
) (*delivery.Dispatcher, error) {
	if d.Keys == nil {
		return nil, fmt.Errorf("CONCORD_DISPATCH_DRIVER=%s: CONCORD_KEYS_DRIVER is required (DKIM keys are sealed)", cfg.DispatchDriver)
	}
	next, err := buildTransport(cfg)
	if err != nil {
		return nil, err
	}
	s := d.Stores
	disp, err := delivery.New(delivery.Deps{
		Messages: s.Messages, Domains: s.Domains, Credentials: s.Credentials, Suppressions: s.Suppressions,
		Organizations: s.Organizations,
		Blobs:         d.Blobs, Signer: dkim.NewSigner(s.Domains, d.Keys), Transport: next,
		IDs: ids, Clock: clk, Logger: log, MaxMessageBytes: cfg.MaxMessageBytes,
		AllowUnsigned: cfg.Env != config.EnvProd, Unsubscribe: unsub, Meter: d.Meter,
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
func addDeliveryEvents(services *rpc.Services, cfg Config, d Drivers, rep deliveryresult.Observer,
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
		Tx: d.Tx, Suppressions: d.Stores.Suppressions, Codec: codec, Clock: clk, Logger: log, Meter: d.Meter,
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
		if c.identity != nil {
			return c.identity.Close(ctx)
		}
		return nil
	}
}

// loop is one background loop Start runs.
type loop struct {
	name string
	run  func(context.Context) error
}

// loops lists the background loops that are wired, in start order.
func (c *Core) loops() []loop {
	var ls []loop
	if c.queue != nil {
		ls = append(ls, loop{"queue provisioning", c.queue.Run})
	}
	if c.Relay != nil {
		ls = append(ls, loop{"outbox relay", c.Relay.Run})
	}
	if c.Webhooks != nil {
		ls = append(ls, loop{"webhook dispatcher", c.Webhooks.Run})
	}
	if c.Reconciler != nil {
		ls = append(ls, loop{"dns reconciler", c.Reconciler.Run})
	}
	if c.Aggregator != nil {
		ls = append(ls, loop{"usage aggregator", c.Aggregator.Run})
	}
	if c.Purger != nil {
		ls = append(ls, loop{"body purge", c.Purger.Run})
	}
	if c.Rotator != nil {
		ls = append(ls, loop{"dkim rotator", c.Rotator.Run})
	}
	if c.Reputation != nil {
		ls = append(ls, loop{"reputation", c.runReputation})
	}
	if c.OAuth != nil {
		ls = append(ls, loop{"oauth purge", c.OAuth.Run})
	}
	if c.FeedbackPurger != nil {
		ls = append(ls, loop{"feedback purge", c.FeedbackPurger.Run})
	}
	if c.Watchdog != nil {
		ls = append(ls, loop{"dnsbl watchdog", c.Watchdog.Run})
	}
	return ls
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

// buildDomains builds the domain service (its DNS plans naming each
// domain's own report addresses when CONCORD_REPORT_TOKEN_SECRETS is set)
// and the suppression service. tokens is nil without secrets.
func buildDomains(cfg Config, d Drivers, ids ports.IDGenerator, clk ports.Clock, rec *audit.Recorder, log *slog.Logger,
	events ports.DomainEvents,
) (doms *domain.Service, sups *suppression.Service, tokens *feedback.Tokens, err error) {
	if tokens, err = cfg.reportTokens(); err != nil {
		return nil, nil, nil, err
	}
	domCfg := domain.Config{
		SPFInclude: cfg.DNSSPFInclude, ReturnPathHost: cfg.DNSReturnPathHost, DMARCRUA: cfg.DNSDMARCRUA,
		TLSRPTRUA: cfg.DNSTLSRPTRUA, MXHosts: cfg.mxHosts(), MTASTSEnforceAfter: cfg.MTASTSEnforceAfter,
	}
	if tokens != nil {
		domCfg.ReportAddresses = tokens
	}
	s := d.Stores
	doms, err = domain.New(domain.Deps{
		Domains: s.Domains, Tx: d.Tx, Idempotency: s.Idempotency, Keys: d.Keys, Resolver: d.Resolver,
		IDs: ids, Clock: clk, Audit: rec, Logger: log,
		Config: domCfg,
		// domain.verified and domain.dns_degraded webhooks when enabled.
		Events: events, Meter: d.Meter,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("app: domains: %w", err)
	}
	sups, err = suppression.New(suppression.Deps{
		Suppressions: s.Suppressions, Tx: d.Tx, Idempotency: s.Idempotency, IDs: ids, Clock: clk, Audit: rec,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("app: suppressions: %w", err)
	}
	return doms, sups, tokens, nil
}
