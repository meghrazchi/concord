package rpc

import (
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// DeliveryWriteTimeout is the write deadline of a DeliveryService request.
// It replaces the server-wide WriteTimeout (30 s by default) for that
// route only, because a delivery may legitimately take up to
// mailq.MaxDeliverCallTimeout: over HTTP/2 the server timeout would reset
// the stream and cancel the delivery mid-SMTP.
const DeliveryWriteTimeout = mailq.MaxDeliverCallTimeout + 30*time.Second

// DefaultReadMaxBytes bounds one MessageService request message (raw
// submissions arrive in 1 MiB frames; a SendMessage with attachments stays
// below the 25 MiB message limit plus encoding overhead).
const DefaultReadMaxBytes = 40 << 20

// IdentityReadMaxBytes bounds one request message of the credential, domain,
// suppression, audit, webhook and usage services, whose messages are small.
// Connect reads a unary body before the authentication interceptor runs, so
// this is also the most an unauthenticated caller can make the core buffer
// per request.
const IdentityReadMaxBytes = 1 << 20

// DNSProviderWriteTimeout is the write deadline of a DNSProviderService
// request. It replaces the server-wide WriteTimeout for that route only:
// an apply makes several calls to a third-party DNS API (each bounded by
// CONCORD_DNS_PROVIDER_TIMEOUT, at most 25 s), may restore deleted records,
// and then verifies the domain.
const DNSProviderWriteTimeout = 2*time.Minute + 30*time.Second

// DeliveryEventsReadMaxBytes bounds one DeliveryEventService request (500
// results with diagnostics).
const DeliveryEventsReadMaxBytes = 4 << 20

// Services are the Mail Core handlers Mount serves. Nil handlers are not
// mounted.
type Services struct {
	// Authenticator resolves bearer keys; required.
	Authenticator Authenticator
	// AccessTokens resolves OAuth access tokens on the tenant services;
	// nil refuses them (OAuth disabled).
	AccessTokens AccessTokenAuthenticator
	// Sessions resolves the console sessions the console adapter forwards
	// to the tenant services (with ConsoleAuthenticator as the proof of
	// who forwards them); nil refuses sessions there.
	Sessions SessionAuthenticator
	// Credentials serves CredentialService.
	Credentials corev1connect.CredentialServiceHandler
	// Domains serves DomainService.
	Domains corev1connect.DomainServiceHandler
	// Suppressions serves SuppressionService.
	Suppressions corev1connect.SuppressionServiceHandler
	// Audit serves AuditService.
	Audit corev1connect.AuditServiceHandler
	// Privacy serves PrivacyService (data exports).
	Privacy corev1connect.PrivacyServiceHandler
	// Messages serves MessageService.
	Messages corev1connect.MessageServiceHandler
	// Contacts serves ContactService (ContactReadMaxBytes per request: an
	// import file travels in one message).
	Contacts corev1connect.ContactServiceHandler
	// Templates serves TemplateService.
	Templates corev1connect.TemplateServiceHandler
	// Webhooks serves WebhookService.
	Webhooks corev1connect.WebhookServiceHandler
	// Usage serves UsageService.
	Usage corev1connect.UsageServiceHandler
	// Billing serves BillingService.
	Billing corev1connect.BillingServiceHandler
	// Credits serves CreditService (the read-only credit ledger).
	Credits corev1connect.CreditServiceHandler
	// Reputation serves ReputationService.
	Reputation corev1connect.ReputationServiceHandler
	// DNSProviders serves DNSProviderService (with its own write deadline,
	// DNSProviderWriteTimeout).
	DNSProviders corev1connect.DNSProviderServiceHandler

	// ServiceAuthenticator authenticates platform services; required when
	// a service-only handler (Delivery, DeliveryEvents) is set.
	ServiceAuthenticator ServiceAuthenticator
	// Delivery serves the worker-only DeliveryService behind the service
	// interceptor (tenant credentials are refused).
	Delivery corev1connect.DeliveryServiceHandler
	// DeliveryEvents serves DeliveryEventService behind the service
	// interceptor (tenant credentials are refused).
	DeliveryEvents corev1connect.DeliveryEventServiceHandler

	// ConsoleAuthenticator authenticates the console adapter
	// (CONCORD_CONSOLE_TOKEN); required when Identity is set. It is separate
	// from ServiceAuthenticator so the worker token cannot reach the
	// identity plane and the console token cannot reach delivery.
	ConsoleAuthenticator ServiceAuthenticator
	// Identity serves the console-only IdentityService.
	Identity corev1connect.IdentityServiceHandler
	// OAuth serves the console-only OAuthService (behind
	// ConsoleAuthenticator, like Identity).
	OAuth corev1connect.OAuthServiceHandler
	// Organization serves the console-only OrganizationService (behind
	// ConsoleAuthenticator, like Identity).
	Organization corev1connect.OrganizationServiceHandler

	// AdminAuthenticator authenticates platform staff tooling
	// (CONCORD_ADMIN_TOKEN); required when Admin is set. Separate, like the
	// edge's, so no other token reaches AdminService and the admin token
	// reaches nothing else.
	AdminAuthenticator ServiceAuthenticator
	// Admin serves the staff-only AdminService.
	Admin corev1connect.AdminServiceHandler

	// EdgeAuthenticator authenticates the edge role of concord-api
	// (CONCORD_EDGE_TOKEN); required when Edge is set. Like the console's,
	// it is separate so no other service token reaches EdgeService and the
	// edge token reaches nothing else.
	EdgeAuthenticator ServiceAuthenticator
	// Edge serves the edge-only EdgeService (one-click unsubscribe and
	// MTA-STS policies).
	Edge corev1connect.EdgeServiceHandler
	// Certificate serves the edge-only CertificateService (per-domain TLS
	// certificates); it is behind the same EdgeAuthenticator.
	Certificate corev1connect.CertificateServiceHandler

	// Feedback serves the tenant FeedbackService (DMARC and TLS report
	// summaries).
	Feedback corev1connect.FeedbackServiceHandler
	// ReportsAuthenticator authenticates the report mailbox and operators
	// importing reports (CONCORD_REPORTS_TOKEN); required when
	// FeedbackIngest is set. Separate, like the edge's.
	ReportsAuthenticator ServiceAuthenticator
	// FeedbackIngest serves the reports-only FeedbackIngestService.
	FeedbackIngest corev1connect.FeedbackIngestServiceHandler

	// Inbox serves the tenant InboxService.
	Inbox corev1connect.InboxServiceHandler
	// InboxAuthenticator authenticates concord-inbox (CONCORD_INBOX_TOKEN);
	// required when InboxSync is set. Separate, like the edge's, so no other
	// service token reaches InboxSyncService and the inbox token reaches
	// nothing else.
	InboxAuthenticator ServiceAuthenticator
	// InboxSync serves the inbox-only InboxSyncService.
	InboxSync corev1connect.InboxSyncServiceHandler

	// Campaigns serves the tenant CampaignService.
	Campaigns corev1connect.CampaignServiceHandler
	// Settings serves the tenant SettingsService.
	Settings corev1connect.SettingsServiceHandler
	// Schedules serves the tenant ScheduleService.
	Schedules corev1connect.ScheduleServiceHandler
	// SchedulerAuthenticator authenticates concord-scheduler
	// (CONCORD_SCHEDULER_TOKEN); required when Scheduler is set. Separate,
	// like the edge's, so no other service token reaches SchedulerService
	// and the scheduler token reaches nothing else.
	SchedulerAuthenticator ServiceAuthenticator
	// Scheduler serves the scheduler-only SchedulerService (claim, execute
	// and renew under a fencing epoch).
	Scheduler corev1connect.SchedulerServiceHandler

	// RelayAuthenticator authenticates the mailbox relay of concord-smtp
	// (CONCORD_RELAY_TOKEN); required when Relay is set. Separate, like the
	// edge's, so no tenant key and no other service token reaches
	// MailboxRelayService and the relay token reaches nothing else.
	RelayAuthenticator ServiceAuthenticator
	// MailScan serves MailScanService to mailbox app passwords
	// (DefaultReadMaxBytes per request, like MessageService).
	MailScan corev1connect.MailScanServiceHandler
	// Relay serves the relay-only MailboxRelayService (DefaultReadMaxBytes
	// per request, like MessageService).
	Relay corev1connect.MailboxRelayServiceHandler
}

// validate checks that every mounted handler has its authenticator.
func (s *Services) validate() error {
	if s.Authenticator == nil {
		return errors.New("rpc: a mux and an Authenticator are required")
	}
	if (s.Delivery != nil || s.DeliveryEvents != nil) && s.ServiceAuthenticator == nil {
		return errors.New("rpc: DeliveryService and DeliveryEventService require a ServiceAuthenticator")
	}
	if s.Sessions != nil && s.ConsoleAuthenticator == nil {
		return errors.New("rpc: Sessions require a ConsoleAuthenticator")
	}
	if (s.Identity != nil || s.OAuth != nil || s.Organization != nil) && s.ConsoleAuthenticator == nil {
		return errors.New("rpc: IdentityService, OAuthService and OrganizationService require a ConsoleAuthenticator")
	}
	return s.validateOperatorServices()
}

// validateOperatorServices checks the staff, edge and report ingestion
// handlers, then the inbox and relay ones.
func (s *Services) validateOperatorServices() error {
	if s.Admin != nil && s.AdminAuthenticator == nil {
		return errors.New("rpc: AdminService requires an AdminAuthenticator")
	}
	if s.Edge != nil && s.EdgeAuthenticator == nil {
		return errors.New("rpc: EdgeService requires an EdgeAuthenticator")
	}
	if s.Certificate != nil && s.EdgeAuthenticator == nil {
		return errors.New("rpc: CertificateService requires an EdgeAuthenticator")
	}
	if s.FeedbackIngest != nil && s.ReportsAuthenticator == nil {
		return errors.New("rpc: FeedbackIngestService requires a ReportsAuthenticator")
	}
	return s.validateInboxServices()
}

func (s *Services) validateInboxServices() error {
	if s.InboxSync != nil && s.InboxAuthenticator == nil {
		return errors.New("rpc: InboxSyncService requires an InboxAuthenticator")
	}
	if s.Relay != nil && s.RelayAuthenticator == nil {
		return errors.New("rpc: MailboxRelayService requires a RelayAuthenticator")
	}
	if s.Scheduler != nil && s.SchedulerAuthenticator == nil {
		return errors.New("rpc: SchedulerService requires a SchedulerAuthenticator")
	}
	return nil
}

// Mount registers every non-nil handler of s on mux behind the
// authentication interceptor, which runs after any interceptor passed in
// opts (so tracing and metrics see authentication failures). Requests are
// bounded by IdentityReadMaxBytes, MessageService requests by
// DefaultReadMaxBytes, DeliveryEventService requests by
// DeliveryEventsReadMaxBytes; a connect.WithReadMaxBytes in opts overrides
// them. The service-only handlers (Delivery, DeliveryEvents) use the service
// interceptor over s.ServiceAuthenticator instead of the tenant one, and
// DeliveryService gets its own write deadline (DeliveryWriteTimeout).
func Mount(mux *http.ServeMux, services Services, opts ...connect.HandlerOption) error {
	if mux == nil {
		return errors.New("rpc: a mux is required")
	}
	if err := services.validate(); err != nil {
		return err
	}
	withLimit := func(limit int) []connect.HandlerOption {
		out := make([]connect.HandlerOption, 0, len(opts)+2)
		out = append(out, connect.WithReadMaxBytes(limit))
		out = append(out, opts...)
		return append(out, connect.WithInterceptors(authInterceptor{
			auth: services.Authenticator, access: services.AccessTokens,
			sessions: services.Sessions, console: services.ConsoleAuthenticator,
		}))
	}
	all := withLimit(IdentityReadMaxBytes)
	mountTenantReads(mux, services, all)
	if services.Privacy != nil {
		mux.Handle(corev1connect.NewPrivacyServiceHandler(services.Privacy, all...))
	}
	if services.DNSProviders != nil {
		path, h := corev1connect.NewDNSProviderServiceHandler(services.DNSProviders, all...)
		mux.Handle(path, withWriteDeadline(h, DNSProviderWriteTimeout))
	}
	if services.Messages != nil {
		mux.Handle(corev1connect.NewMessageServiceHandler(services.Messages, withLimit(DefaultReadMaxBytes)...))
	}
	if services.Contacts != nil {
		mux.Handle(corev1connect.NewContactServiceHandler(services.Contacts, withLimit(ContactReadMaxBytes)...))
	}
	if services.MailScan != nil {
		mux.Handle(corev1connect.NewMailScanServiceHandler(services.MailScan, withLimit(DefaultReadMaxBytes)...))
	}
	mountServiceOnly(mux, &services, opts)
	return nil
}

// mountServiceOnly registers the handlers that answer service principals
// only, each behind the service interceptor over its own authenticator.
func mountServiceOnly(mux *http.ServeMux, services *Services, opts []connect.HandlerOption) {
	withServiceAuth := func(auth ServiceAuthenticator, limit int) []connect.HandlerOption {
		out := make([]connect.HandlerOption, 0, len(opts)+2)
		out = append(out, connect.WithReadMaxBytes(limit))
		out = append(out, opts...)
		return append(out, connect.WithInterceptors(serviceInterceptor{auth: auth}))
	}
	withService := func(limit int) []connect.HandlerOption { return withServiceAuth(services.ServiceAuthenticator, limit) }
	if services.Identity != nil {
		mux.Handle(corev1connect.NewIdentityServiceHandler(services.Identity, withServiceAuth(services.ConsoleAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.OAuth != nil {
		mux.Handle(corev1connect.NewOAuthServiceHandler(services.OAuth, withServiceAuth(services.ConsoleAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Organization != nil {
		mux.Handle(corev1connect.NewOrganizationServiceHandler(services.Organization, withServiceAuth(services.ConsoleAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Admin != nil {
		mux.Handle(corev1connect.NewAdminServiceHandler(services.Admin, withServiceAuth(services.AdminAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Edge != nil {
		mux.Handle(corev1connect.NewEdgeServiceHandler(services.Edge, withServiceAuth(services.EdgeAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Certificate != nil {
		mux.Handle(corev1connect.NewCertificateServiceHandler(services.Certificate, withServiceAuth(services.EdgeAuthenticator, CertificateReadMaxBytes)...))
	}
	if services.FeedbackIngest != nil {
		mux.Handle(corev1connect.NewFeedbackIngestServiceHandler(services.FeedbackIngest,
			withServiceAuth(services.ReportsAuthenticator, FeedbackIngestReadMaxBytes)...))
	}
	if services.InboxSync != nil {
		mux.Handle(corev1connect.NewInboxSyncServiceHandler(services.InboxSync, withServiceAuth(services.InboxAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Scheduler != nil {
		mux.Handle(corev1connect.NewSchedulerServiceHandler(services.Scheduler, withServiceAuth(services.SchedulerAuthenticator, IdentityReadMaxBytes)...))
	}
	if services.Relay != nil {
		mux.Handle(corev1connect.NewMailboxRelayServiceHandler(services.Relay, withServiceAuth(services.RelayAuthenticator, DefaultReadMaxBytes)...))
	}
	if services.Delivery != nil {
		path, h := corev1connect.NewDeliveryServiceHandler(services.Delivery, withService(IdentityReadMaxBytes)...)
		mux.Handle(path, withWriteDeadline(h, DeliveryWriteTimeout))
	}
	if services.DeliveryEvents != nil {
		mux.Handle(corev1connect.NewDeliveryEventServiceHandler(services.DeliveryEvents, withService(DeliveryEventsReadMaxBytes)...))
	}
}

// withWriteDeadline sets the write deadline of every request of h to d from
// its start, overriding the server's WriteTimeout. A writer that cannot set
// deadlines keeps the server's.
func withWriteDeadline(h http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d)); err != nil {
			// Unsupported writer: the server's WriteTimeout applies.
			h.ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// mountTenantReads registers the tenant services that share the default
// request limit and options all.
func mountTenantReads(mux *http.ServeMux, services Services, all []connect.HandlerOption) {
	if services.Credentials != nil {
		mux.Handle(corev1connect.NewCredentialServiceHandler(services.Credentials, all...))
	}
	if services.Domains != nil {
		mux.Handle(corev1connect.NewDomainServiceHandler(services.Domains, all...))
	}
	if services.Suppressions != nil {
		mux.Handle(corev1connect.NewSuppressionServiceHandler(services.Suppressions, all...))
	}
	if services.Audit != nil {
		mux.Handle(corev1connect.NewAuditServiceHandler(services.Audit, all...))
	}
	if services.Templates != nil {
		mux.Handle(corev1connect.NewTemplateServiceHandler(services.Templates, all...))
	}
	if services.Webhooks != nil {
		mux.Handle(corev1connect.NewWebhookServiceHandler(services.Webhooks, all...))
	}
	if services.Feedback != nil {
		mux.Handle(corev1connect.NewFeedbackServiceHandler(services.Feedback, all...))
	}
	if services.Inbox != nil {
		mux.Handle(corev1connect.NewInboxServiceHandler(services.Inbox, all...))
	}
	if services.Schedules != nil {
		mux.Handle(corev1connect.NewScheduleServiceHandler(services.Schedules, all...))
	}
	if services.Campaigns != nil {
		mux.Handle(corev1connect.NewCampaignServiceHandler(services.Campaigns, all...))
	}
	if services.Settings != nil {
		mux.Handle(corev1connect.NewSettingsServiceHandler(services.Settings, all...))
	}
	mountAccountReads(mux, services, all)
}

// mountAccountReads registers the account services (billing, credits, usage
// and reputation) that share the default request limit.
func mountAccountReads(mux *http.ServeMux, services Services, all []connect.HandlerOption) {
	if services.Billing != nil {
		mux.Handle(corev1connect.NewBillingServiceHandler(services.Billing, all...))
	}
	if services.Credits != nil {
		mux.Handle(corev1connect.NewCreditServiceHandler(services.Credits, all...))
	}
	if services.Usage != nil {
		mux.Handle(corev1connect.NewUsageServiceHandler(services.Usage, all...))
	}
	if services.Reputation != nil {
		mux.Handle(corev1connect.NewReputationServiceHandler(services.Reputation, all...))
	}
}
