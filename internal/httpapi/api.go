// Package httpapi is the public REST adapter of concord-api. It converts JSON
// to the Mail Core's ConnectRPC messages and back, forwards the caller's
// Authorization header unchanged (the core is the only authority for tenant
// and scope), and renders every failure as RFC 9457 problem+json using the
// shared reason table. It never imports internal/core (depguard).
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Defaults.
const (
	// DefaultMaxBodyBytes is the request body limit (1 MB).
	DefaultMaxBodyBytes = 1 << 20
	// DefaultCoreTimeout bounds one call to the core.
	DefaultCoreTimeout = 30 * time.Second
)

// ToolsPrefix is where the optional tools handler is mounted (Options.Extra).
const ToolsPrefix = "/v1/tools"

// Options configures New.
type Options struct {
	// CoreURL is the base URL of the Mail Core (CONCORD_CORE_URL). Required.
	CoreURL string
	// HTTPClient talks to the core; nil uses a client with CoreTimeout.
	HTTPClient connect.HTTPClient
	// CoreTimeout bounds each core call; zero means DefaultCoreTimeout.
	CoreTimeout time.Duration
	// Logger receives access logs; nil discards them.
	Logger *slog.Logger
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// RateLimit configures the per-credential limiter; zero uses DefaultRateLimit.
	RateLimit RateLimit
	// MaxBodyBytes caps request bodies; zero means DefaultMaxBodyBytes.
	MaxBodyBytes int64
	// Extra mounts additional handlers behind the same middleware. The only
	// supported key is ToolsPrefix ("/v1/tools"): the handler serves that path
	// and everything below it.
	Extra map[string]http.Handler
	// ConsoleToken is the service token of the console identity plane
	// (CONCORD_CONSOLE_TOKEN). When set, the console endpoints are served
	// under ConsolePrefix; empty disables them.
	ConsoleToken string
	// ConsoleOrigin is the only origin allowed to make unsafe console
	// requests (CONCORD_CONSOLE_ORIGIN), for example
	// https://console.example.com. Required with ConsoleToken.
	ConsoleOrigin string
	// OAuth serves the OAuth 2.1 authorization server endpoints of the MCP
	// server on the console origin, which is the issuer
	// (CONCORD_OAUTH_ENABLED; requires ConsoleToken and the core's
	// CONCORD_OAUTH_RESOURCES).
	OAuth bool
	// TrustedProxies are the proxies in front of the API
	// (CONCORD_TRUSTED_PROXIES): when the TCP peer is one of them, the
	// client is the right-most X-Forwarded-For entry that is not. Empty
	// trusts no header: the peer is the client (every per-address limit
	// then applies to the proxy as a whole).
	TrustedProxies []netip.Prefix
	// Webmail serves the JMAP proxy for webmail clients under WebmailPrefix
	// (docs/INBOX.md section 6); nil disables it.
	Webmail *WebmailOptions
}

func (o Options) withDefaults() Options {
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.RateLimit.Rate <= 0 || o.RateLimit.Burst <= 0 {
		o.RateLimit = DefaultRateLimit
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if o.CoreTimeout <= 0 {
		o.CoreTimeout = DefaultCoreTimeout
	}
	return o
}

type route struct {
	method, path string
	handler      http.HandlerFunc
}

// API is the REST adapter handler.
type API struct {
	http.Handler
	mux          *http.ServeMux
	routes       []route
	messages     corev1connect.MessageServiceClient
	domains      corev1connect.DomainServiceClient
	suppress     corev1connect.SuppressionServiceClient
	credentials  corev1connect.CredentialServiceClient
	webhooks     corev1connect.WebhookServiceClient
	templates    corev1connect.TemplateServiceClient
	usage        corev1connect.UsageServiceClient
	billing      corev1connect.BillingServiceClient
	credits      corev1connect.CreditServiceClient
	audit        corev1connect.AuditServiceClient
	privacy      corev1connect.PrivacyServiceClient
	reputation   corev1connect.ReputationServiceClient
	feedback     corev1connect.FeedbackServiceClient
	dnsProviders corev1connect.DNSProviderServiceClient
	inbox        corev1connect.InboxServiceClient
	schedules    corev1connect.ScheduleServiceClient
	contacts     corev1connect.ContactServiceClient
	campaigns    corev1connect.CampaignServiceClient
	settings     corev1connect.SettingsServiceClient
	timeout      time.Duration
	// consoleToken authenticates the console session forwarded to the core
	// (empty when the console is off).
	consoleToken string
}

// New builds the REST API. It never opens a connection: the core is dialed on
// the first request.
func New(opts Options) (*API, error) {
	coreEndpoint, err := url.Parse(opts.CoreURL)
	if err != nil || (coreEndpoint.Scheme != "http" && coreEndpoint.Scheme != "https") || coreEndpoint.Host == "" {
		return nil, errors.New("httpapi: CoreURL must be an absolute http(s) URL")
	}
	if err := validateExtra(opts.Extra); err != nil {
		return nil, err
	}
	opts = opts.withDefaults()
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: opts.CoreTimeout}
	}
	base := coreEndpoint.String()
	api := &API{
		mux:          http.NewServeMux(),
		messages:     corev1connect.NewMessageServiceClient(httpClient, base),
		domains:      corev1connect.NewDomainServiceClient(httpClient, base),
		suppress:     corev1connect.NewSuppressionServiceClient(httpClient, base),
		credentials:  corev1connect.NewCredentialServiceClient(httpClient, base),
		webhooks:     corev1connect.NewWebhookServiceClient(httpClient, base),
		templates:    corev1connect.NewTemplateServiceClient(httpClient, base),
		usage:        corev1connect.NewUsageServiceClient(httpClient, base),
		billing:      corev1connect.NewBillingServiceClient(httpClient, base),
		credits:      corev1connect.NewCreditServiceClient(httpClient, base),
		audit:        corev1connect.NewAuditServiceClient(httpClient, base),
		privacy:      corev1connect.NewPrivacyServiceClient(httpClient, base),
		reputation:   corev1connect.NewReputationServiceClient(httpClient, base),
		feedback:     corev1connect.NewFeedbackServiceClient(httpClient, base),
		dnsProviders: corev1connect.NewDNSProviderServiceClient(httpClient, base),
		inbox:        corev1connect.NewInboxServiceClient(httpClient, base),
		schedules:    corev1connect.NewScheduleServiceClient(httpClient, base),
		contacts:     corev1connect.NewContactServiceClient(httpClient, base),
		campaigns:    corev1connect.NewCampaignServiceClient(httpClient, base),
		settings:     corev1connect.NewSettingsServiceClient(httpClient, base),
		timeout:      opts.CoreTimeout,
	}
	api.routes = api.buildRoutes()
	consoleOrigin := ""
	if opts.ConsoleToken != "" {
		c, err := newConsole(api, httpClient, base, opts.ConsoleToken, opts.ConsoleOrigin, opts.Now)
		if err != nil {
			return nil, err
		}
		api.consoleToken, consoleOrigin = opts.ConsoleToken, c.origin
		api.routes = append(api.routes, c.routes()...)
		if opts.OAuth {
			c.oauth = corev1connect.NewOAuthServiceClient(httpClient, base)
			api.routes = append(api.routes, c.oauthRoutes()...)
		}
	} else if opts.OAuth {
		return nil, errors.New("httpapi: OAuth requires ConsoleToken (consent runs in a console session)")
	}
	if err := api.addWebmail(opts); err != nil {
		return nil, err
	}
	for _, rt := range api.routes {
		api.mux.HandleFunc(rt.method+" "+rt.path, rt.handler)
	}
	if h, ok := opts.Extra[ToolsPrefix]; ok && h != nil {
		api.mux.Handle(ToolsPrefix, h)
		api.mux.Handle(ToolsPrefix+"/", h)
	}

	var h http.Handler = http.HandlerFunc(api.dispatch)
	h = bodyLimit(opts.MaxBodyBytes, h)
	h = rateLimit(opts.RateLimit, opts.Now, h)
	h = withSessionAuth(consoleOrigin, h)
	h = recoverer(opts.Logger, h)
	h = accessLog(opts.Logger, opts.Now, h)
	h = clientAddress(opts.TrustedProxies, h)
	h = requestID(h)
	api.Handler = h
	return api, nil
}

// validateExtra refuses an Extra mount other than ToolsPrefix.
func validateExtra(extra map[string]http.Handler) error {
	for k := range extra {
		if k != ToolsPrefix {
			return fmt.Errorf("httpapi: unsupported Extra mount %q", k)
		}
	}
	return nil
}

// Routes lists the registered routes as "METHOD /path" (tools excluded).
func (a *API) Routes() []string {
	out := mapSlice(a.routes, func(r route) string { return r.method + " " + r.path })
	slices.Sort(out)
	return out
}

func (a *API) buildRoutes() []route {
	return []route{
		{"GET", "/v1/openapi.json", serveOpenAPI},
		{"POST", "/v1/send/transactional", a.sendTransactional},
		{"POST", "/v1/messages/lint", a.lintMessage},
		{"GET", "/v1/messages/{id}", a.getMessage},
		{"GET", "/v1/messages/{id}/events", a.listMessageEvents},
		{"POST", "/v1/domains", a.createDomain},
		{"GET", "/v1/domains", a.listDomains},
		{"GET", "/v1/domains/{id}", a.getDomain},
		{"PATCH", "/v1/domains/{id}", a.updateDomain},
		{"DELETE", "/v1/domains/{id}", a.deleteDomain},
		{"GET", "/v1/domains/{id}/dns-plan", a.getDNSPlan},
		{"GET", "/v1/domains/{id}/dmarc", a.getDMARCSummary},
		{"GET", "/v1/domains/{id}/tls-reports", a.getTLSReportSummary},
		{"POST", "/v1/domains/{id}/verify", a.verifyDomain},
		{"POST", "/v1/domains/{id}/dkim/rotate", a.rotateDKIM},
		{"POST", "/v1/domain-disputes", a.openDomainDispute},
		{"POST", "/v1/domains/{id}/dns-connection", a.connectDNSProvider},
		{"GET", "/v1/domains/{id}/dns-connection", a.getDNSConnection},
		{"DELETE", "/v1/domains/{id}/dns-connection", a.deleteDNSConnection},
		{"POST", "/v1/domains/{id}/dns-connection/apply", a.applyDNSPlan},
		{"GET", "/v1/domains/{id}/inbound", a.getInboundSettings},
		{"PATCH", "/v1/domains/{id}/inbound", a.updateInboundSettings},
		{"POST", "/v1/domains/{id}/mailboxes", a.createMailbox},
		{"GET", "/v1/domains/{id}/mailboxes", a.listMailboxes},
		{"GET", "/v1/domains/{id}/mailboxes/{mailbox_id}", a.getMailbox},
		{"PATCH", "/v1/domains/{id}/mailboxes/{mailbox_id}", a.updateMailbox},
		{"DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}", a.deleteMailbox},
		{"POST", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords", a.createAppPassword},
		{"GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords", a.listAppPasswords},
		{"DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords/{app_password_id}", a.revokeAppPassword},
		{"GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares", a.listMailboxShares},
		{"PUT", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}", a.putMailboxShare},
		{"DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}", a.deleteMailboxShare},
		{"POST", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests", a.createMailboxDataRequest},
		{"GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests", a.listMailboxDataRequests},
		{"GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests/{request_id}", a.getMailboxDataRequest},
		{"POST", "/v1/domains/{id}/aliases", a.createAlias},
		{"GET", "/v1/domains/{id}/aliases", a.listAliases},
		{"DELETE", "/v1/domains/{id}/aliases/{alias_id}", a.deleteAlias},
		{"POST", "/v1/domains/{id}/inbound-routes", a.createInboundRoute},
		{"GET", "/v1/domains/{id}/inbound-routes", a.listInboundRoutes},
		{"GET", "/v1/domains/{id}/inbound-routes/{route_id}", a.getInboundRoute},
		{"DELETE", "/v1/domains/{id}/inbound-routes/{route_id}", a.deleteInboundRoute},
		{"GET", "/v1/mail/search", a.searchMail},
		{"GET", "/v1/dns-providers", a.listDNSProviders},
		{"GET", "/v1/dns-connections", a.listDNSConnections},
		{"GET", "/v1/suppressions", a.listSuppressions},
		{"POST", "/v1/suppressions", a.addSuppression},
		{"GET", "/v1/suppressions/check", a.checkSuppression},
		{"DELETE", "/v1/suppressions/{email}", a.removeSuppression},
		{"POST", "/v1/contacts", a.upsertContact},
		{"GET", "/v1/contacts", a.listContacts},
		{"POST", contactImportPath, a.importContacts},
		{"GET", "/v1/contacts/imports/{id}", a.getImportJob},
		{"GET", "/v1/contacts/{id}", a.getContact},
		{"DELETE", "/v1/contacts/{id}", a.deleteContact},
		{"POST", "/v1/contacts/{id}/confirmation-token", a.issueConfirmationToken},
		{"POST", "/v1/contacts/{id}/confirmation", a.requestConfirmation},
		{"POST", "/v1/contacts/{id}/export", a.exportContact},
		{"POST", "/v1/contacts/{id}/erase", a.eraseContact},
		{"POST", "/v1/audiences", a.createAudience},
		{"GET", "/v1/audiences", a.listAudiences},
		{"POST", "/v1/audiences/preview", a.previewSegment},
		{"GET", "/v1/audiences/{id}", a.getAudience},
		{"PATCH", "/v1/audiences/{id}", a.updateAudience},
		{"DELETE", "/v1/audiences/{id}", a.deleteAudience},
		{"POST", "/v1/audiences/{id}/members", a.addAudienceMembers},
		{"POST", "/v1/audiences/{id}/members/remove", a.removeAudienceMembers},
		{"POST", "/v1/credentials", a.createCredential},
		{"GET", "/v1/credentials", a.listCredentials},
		{"DELETE", "/v1/credentials/{id}", a.revokeCredential},
		{"POST", "/v1/webhooks", a.createWebhook},
		{"GET", "/v1/webhooks", a.listWebhooks},
		{"DELETE", "/v1/webhooks/{id}", a.deleteWebhook},
		{"GET", "/v1/webhooks/{id}/deliveries", a.listWebhookDeliveries},
		{"POST", "/v1/webhooks/deliveries/{id}/replay", a.replayWebhookDelivery},
		{"POST", "/v1/schedules", a.createSchedule},
		{"GET", "/v1/schedules", a.listSchedules},
		{"GET", "/v1/schedules/{id}", a.getSchedule},
		{"POST", "/v1/schedules/{id}/pause", a.pauseSchedule},
		{"POST", "/v1/schedules/{id}/resume", a.resumeSchedule},
		{"DELETE", "/v1/schedules/{id}", a.cancelSchedule},
		{"POST", "/v1/campaigns", a.createCampaign},
		{"GET", "/v1/campaigns", a.listCampaigns},
		{"GET", "/v1/campaigns/{id}", a.getCampaign},
		{"PATCH", "/v1/campaigns/{id}", a.updateCampaign},
		{"POST", "/v1/campaigns/{id}/schedule", a.scheduleCampaign},
		{"POST", "/v1/campaigns/{id}/pause", a.pauseCampaign},
		{"POST", "/v1/campaigns/{id}/resume", a.resumeCampaign},
		{"POST", "/v1/campaigns/{id}/cancel", a.cancelCampaign},
		{"POST", "/v1/templates", a.upsertTemplate},
		{"GET", "/v1/templates", a.listTemplates},
		{"POST", "/v1/templates/validate", a.validateTemplate},
		{"GET", "/v1/templates/{id}", a.getTemplate},
		{"DELETE", "/v1/templates/{id}", a.deleteTemplate},
		{"GET", "/v1/templates/{id}/versions", a.listTemplateVersions},
		{"POST", "/v1/templates/{id}/preview", a.previewTemplate},
		{"POST", "/v1/templates/{id}/versions/{version}/publish", a.publishTemplateVersion},
		{"GET", "/v1/settings", a.listSettings},
		{"GET", "/v1/settings/{key}", a.getSetting},
		{"PATCH", "/v1/settings/{key}", a.updateSetting},
		{"GET", "/v1/usage", a.getUsage},
		{"POST", "/v1/billing/checkout", a.createCheckout},
		{"POST", "/v1/billing/portal", a.createPortal},
		{"POST", "/v1/billing/credits/checkout", a.createCreditCheckout},
		{"GET", "/v1/credits", a.getCredits},
		{"GET", "/v1/credits/ledger", a.listCreditLedger},
		{"GET", "/v1/reputation", a.getReputation},
		{"GET", "/v1/audit", a.listAuditEvents},
		{"POST", "/v1/privacy/exports", a.createPrivacyExport},
		{"GET", "/v1/privacy/exports", a.listPrivacyExports},
		{"GET", "/v1/privacy/exports/{id}", a.getPrivacyExport},
		{"GET", "/v1/privacy/exports/{id}/download", a.downloadPrivacyExport},
	}
}

// probe captures the status the mux would write for an unmatched request.
type probe struct {
	h    http.Header
	code int
}

func (p *probe) Header() http.Header         { return p.h }
func (p *probe) Write(b []byte) (int, error) { return len(b), nil }
func (p *probe) WriteHeader(c int)           { p.code = c }

// dispatch routes the request. Unmatched paths and methods get problem+json
// instead of the mux's plain-text bodies.
func (a *API) dispatch(w http.ResponseWriter, r *http.Request) {
	h, pattern := a.mux.Handler(r)
	if pattern == "" {
		p := &probe{h: http.Header{}}
		h.ServeHTTP(p, r)
		if p.code == http.StatusMethodNotAllowed {
			w.Header().Set("Allow", p.h.Get("Allow"))
			writeProblem(w, r, http.StatusMethodNotAllowed, reason.InvalidArgument, "This method is not allowed for this path.", "", 0)
			return
		}
		writeProblem(w, r, http.StatusNotFound, reason.NotFound, "No such endpoint.", "", 0)
		return
	}
	setRoute(r, pattern)
	a.mux.ServeHTTP(w, r)
}

// call performs one core RPC: it requires a Bearer Authorization header,
// forwards it unchanged with the request ID, and applies the call timeout.
// On failure it writes the problem and returns ok=false.
func call[Req, Resp any](a *API, w http.ResponseWriter, r *http.Request, msg *Req,
	rpc func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error),
) (*Resp, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), a.timeout)
	defer cancel()
	req := connect.NewRequest(msg)
	coreCredentialHeaders(req.Header(), r, a.consoleToken)
	req.Header().Set(requestIDHeader, requestIDFrom(r.Context()))
	res, err := rpc(ctx, req)
	if err != nil {
		writeCoreError(w, r, err)
		return nil, false
	}
	return res.Msg, true
}

// authorize rejects a request without a well-formed Bearer header (or an
// accepted console session, see session.go) before any core call is made.
func authorize(w http.ResponseWriter, r *http.Request) bool {
	if _, ok := sessionCredentialFrom(r.Context()); ok {
		return true
	}
	if _, err := authn.BearerToken(r.Header); err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="concord"`)
		writeProblem(w, r, 0, reason.Unauthenticated, "", "", 0)
		return false
	}
	return true
}
