package rpc_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/billing/memory"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/campaign"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/idgen"
	inboxuc "github.com/meghrazchi/concord/internal/core/inbox"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/policy/policytest"
	"github.com/meghrazchi/concord/internal/core/privacy"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/scan/noop"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/search"
	searchmemory "github.com/meghrazchi/concord/internal/search/memory"
)

// isolationStack is the identity stack plus the real message, inbox and
// feedback services, all over one memory store, so a single mux serves every
// tenant-facing RPC with real authentication. Organizations A ("acme") and B
// ("globex") come from the identity stack.
type isolationStack struct {
	*identStack
	coreURL string // base URL serving every tenant RPC, for the REST adapter
	// coreClient is the core server's own client, never the process-wide default.
	coreClient *http.Client
	// mailIndex is the search index behind SearchMail; seedMail fills it.
	mailIndex *searchmemory.Index

	realMessages corev1connect.MessageServiceClient
	inbox        corev1connect.InboxServiceClient
	feedback     corev1connect.FeedbackServiceClient
	schedules    corev1connect.ScheduleServiceClient
	contacts     corev1connect.ContactServiceClient
	campaigns    corev1connect.CampaignServiceClient
	settings     corev1connect.SettingsServiceClient
	billing      corev1connect.BillingServiceClient
	credits      corev1connect.CreditServiceClient
	creditSvc    *credits.Service
	// auditLog and privacyExports are the clients of the audit log and of
	// the data exports.
	auditLog       corev1connect.AuditServiceClient
	privacyExports corev1connect.PrivacyServiceClient

	orgs [2]isolationOrg // A and B
}

// isolationOrg is one organization with a resource of every kind. The
// markers are the strings that identify its data: none of them may appear in
// any response given to the other organization.
type isolationOrg struct {
	label string
	id    model.OrgID
	key   string // an API key with every scope

	domainName   string
	domainID     string
	credentialID string
	email        string // suppressed address
	endpointID   string
	contactID    string
	contactEmail string
	audienceID   string
	importID     string
	templateID   string
	templateSlug string
	deliveryID   string
	messageID    string
	mailboxID    string
	granteeID    string // second mailbox, the grantee of the share
	aliasID      string
	routeID      string
	scheduleID   string
	scheduleCopy string // subject of the schedule's payload
	campaignID   string
	campaignName string
	auditAction  string // an audit event only this organization has
	exportID     string // a data export of the organization
	creditID     string // the staff gift in the organization's ledger
	creditReason string // its reason, a text no other organization shares
	creditAmount string // its amount, a number no other organization shares
	settingValue string // the organization's own daily quota, a number no other organization shares
	promoSlug    string // marketing template of the campaign
	appPassword  string
	dataRequest  string
	mailSubject  string // subject of the indexed message in the mailbox
	mailSender   string // sender address of the indexed message
	indexedMail  string // message ID of the indexed message
	markers      []string
}

// newIsolationStack builds the stack and seeds both organizations.
func newIsolationStack(t *testing.T) *isolationStack {
	t.Helper()
	ident := newIdentStack(t)
	stores := ident.store.Stores()
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	log := slog.New(slog.DiscardHandler)
	keys, err := keysmemory.New(nil)
	require.NoError(t, err)
	mailIndex := searchmemory.New()

	engine, err := policy.New(policy.Deps{
		Organizations: ident.store, Domains: ident.store, Suppressions: ident.store, Limiter: ratememory.New(clk),
		Scanner: noop.New(), Reputation: policytest.Reputation{}, Warmup: policytest.Warmup{},
	}, policy.Config{}, clk)
	require.NoError(t, err)
	messages, err := message.NewService(message.Deps{
		Authorize: rpc.RequirePrincipal, Messages: ident.store, Idempotency: ident.store, Transactor: ident.store,
		Blobs: blobmemory.New(), Policy: engine, IDs: ids, Clock: clk, MaxMessageBytes: 4 << 20, Logger: log, Lint: engine, Templates: ident.templateSvc,
	})
	require.NoError(t, err)
	inboxService, err := inboxuc.New(inboxuc.Deps{
		Inbox: stores.Inbox, Domains: stores.Domains, Organizations: stores.Organizations, OrganizationPurge: stores.OrganizationPurge,
		Tx: ident.store, Idempotency: stores.Idempotency, Keys: keys, Resolver: ident.resolver, IDs: ids, Clock: clk,
		Audit: audit.NewRecorder(ids, clk), Search: mailIndex,
	})
	require.NoError(t, err)
	feedbackService, err := feedback.New(feedback.Deps{Tx: ident.store, Domains: stores.Domains, IDs: ids, Clock: clk}, feedback.Config{})
	require.NoError(t, err)

	scheduleService, err := schedule.New(schedule.Deps{
		Schedules: stores.Schedules, Domains: stores.Domains, Tx: ident.store, Idempotency: stores.Idempotency, Sender: messages,
		Templates: ident.templateSvc, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Logger: log,
	})
	require.NoError(t, err)
	contactService, err := contact.NewService(contact.Deps{
		Tx: ident.store, Idempotency: ident.store, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Blobs: blobmemory.New(),
	})
	require.NoError(t, err)

	campaignService, err := campaign.New(campaign.Deps{
		Campaigns: stores.Campaigns, Contacts: stores.Contacts, Schedules: stores.Schedules, Domains: stores.Domains, Tx: ident.store,
		Idempotency: stores.Idempotency, Sender: messages, Templates: ident.templateSvc, Scheduler: scheduleService, IDs: ids, Clock: clk,
		Audit: audit.NewRecorder(ids, clk), Logger: log,
	})
	require.NoError(t, err)
	scheduleService.SetCampaignRunner(campaignService)
	settingsService, err := settings.New(settings.Deps{
		Settings: stores.Settings, Orgs: stores.Organizations, Tx: ident.store, Audit: audit.NewRecorder(ids, clk), Clock: clk,
	})
	require.NoError(t, err)

	creditService, err := credits.New(credits.Deps{
		Tx: ident.store, Credits: stores.Credits, Orgs: stores.Organizations, Settings: settingsService, Audit: audit.NewRecorder(ids, clk), IDs: ids, Clock: clk,
	}, credits.Config{})
	require.NoError(t, err)
	billingService := newIsolationBilling(t, ident, clk, ids, creditService)

	privacyService, err := privacy.NewService(privacy.Deps{
		Tx: ident.store, Exports: stores.Privacy, Blobs: blobmemory.New(), IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
	})
	require.NoError(t, err)

	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: ident.creds,
		Billing:       rpc.NewBillingHandler(billingService, log),
		Credits:       rpc.NewCreditHandler(creditService, log),
		Schedules:     rpc.NewScheduleHandler(scheduleService, scheduleService, log),
		Contacts:      rpc.NewContactHandler(contactService, log),
		Campaigns:     rpc.NewCampaignHandler(campaignService, log),
		Settings:      rpc.NewSettingsHandler(settingsService, log),
		Messages:      rpc.NewMessageHandler(messages, log),
		Inbox:         rpc.NewInboxHandler(inboxService, log),
		Feedback:      rpc.NewFeedbackHandler(feedbackService, log),
		Privacy:       rpc.NewPrivacyHandler(privacyService, log),
	}))
	server := httptest.NewServer(coreFront(t, ident.identityURL, mux))
	t.Cleanup(server.Close)

	stack := &isolationStack{
		identStack:   ident,
		coreURL:      server.URL,
		coreClient:   server.Client(),
		mailIndex:    mailIndex,
		realMessages: corev1connect.NewMessageServiceClient(server.Client(), server.URL),
		inbox:        corev1connect.NewInboxServiceClient(server.Client(), server.URL),
		feedback:     corev1connect.NewFeedbackServiceClient(server.Client(), server.URL),
		schedules:    corev1connect.NewScheduleServiceClient(server.Client(), server.URL),
		contacts:     corev1connect.NewContactServiceClient(server.Client(), server.URL),
		campaigns:    corev1connect.NewCampaignServiceClient(server.Client(), server.URL),
		settings:     corev1connect.NewSettingsServiceClient(server.Client(), server.URL),
		billing:      corev1connect.NewBillingServiceClient(server.Client(), server.URL),
		credits:      corev1connect.NewCreditServiceClient(server.Client(), server.URL),
		creditSvc:    creditService,

		auditLog:       corev1connect.NewAuditServiceClient(server.Client(), server.URL),
		privacyExports: corev1connect.NewPrivacyServiceClient(server.Client(), server.URL),
	}
	stack.orgs[0] = stack.seedOrg(isolationOrg{label: "A", id: ident.orgA, key: ident.adminA, domainName: "acme.com", email: "bob@example.com"})
	stack.orgs[1] = stack.seedOrg(isolationOrg{label: "B", id: ident.orgB, key: ident.adminB, domainName: "globex.com", email: "carol@example.net"})
	return stack
}

// coreFront serves the message, inbox and feedback services from own and sends
// every other RPC to the identity mux, so one URL is a whole Mail Core.
func coreFront(t *testing.T, identityURL string, own *http.ServeMux) http.Handler {
	t.Helper()
	target, err := url.Parse(identityURL)
	require.NoError(t, err)
	front := http.NewServeMux()
	front.Handle("/", httputil.NewSingleHostReverseProxy(target))
	for _, service := range []string{"MessageService", "InboxService", "FeedbackService", "ScheduleService", "ContactService", "CampaignService", "SettingsService", "BillingService", "CreditService", "PrivacyService"} {
		front.Handle("/concord.core.v1."+service+"/", own)
	}
	return front
}

// seedOrg gives org one resource of every kind and returns it with their
// IDs and markers filled in.
func (s *isolationStack) seedOrg(org isolationOrg) isolationOrg {
	s.t.Helper()
	ctx := s.t.Context()
	key, domain := org.key, org.domainName
	tag := org.label

	created, err := s.domains.CreateDomain(ctx, identAuthed(key, &corev1.CreateDomainRequest{Name: domain}))
	require.NoError(s.t, err)
	org.domainID = created.Msg.GetDomain().GetId()
	_, err = s.store.Stores().Domains.UpdateDomainStatus(ctx, org.id, model.DomainID(org.domainID), model.DomainActive, identEpoch)
	require.NoError(s.t, err)

	_, org.credentialID = s.createKey(key, "send:tx")
	_, err = s.suppressions.AddSuppression(ctx, identAuthed(key, &corev1.AddSuppressionRequest{Email: org.email}))
	require.NoError(s.t, err)

	org.endpointID, org.deliveryID = s.seedWebhook(org, "https://hooks.acme.example/"+tag)

	org.templateSlug = "welcome-" + strings.ToLower(tag)
	saved, err := s.templates.UpsertTemplate(ctx, identAuthed(key, &corev1.UpsertTemplateRequest{
		Slug: org.templateSlug, Name: "Welcome " + tag, Subject: "Hello from " + tag, Html: "<p>Template body of " + tag + "</p>",
		Publish: true, IdempotencyKey: "tpl-" + tag,
	}))
	require.NoError(s.t, err)
	org.templateID = saved.Msg.GetTemplate().GetId()

	s.zones.AddZone(domain, dnsCanary, model.ZoneRecord{Name: domain, Type: model.DNSTypeTXT, Value: "v=spf1 mx -all", TTL: 300})
	_, err = s.dnsProviders.ConnectDNSProvider(ctx, identAuthed(key, &corev1.ConnectDNSProviderRequest{
		DomainId: org.domainID, Provider: "memory", Credentials: map[string]string{"api_token": dnsCanary}, IdempotencyKey: "dns-" + tag,
	}))
	require.NoError(s.t, err)

	sent, err := s.realMessages.SendMessage(ctx, identAuthed(key, &corev1.SendMessageRequest{
		From: "billing@" + domain, To: []string{"ana@example.org"}, Subject: "Receipt " + tag, Text: "Thanks", IdempotencyKey: "msg-" + tag,
	}))
	require.NoError(s.t, err)
	org.messageID = sent.Msg.GetMessageId()

	s.seedInbox(&org)
	s.seedMail(&org)
	s.seedSchedule(&org)
	s.seedContacts(&org)
	s.seedCampaign(&org)
	s.seedSetting(&org)
	s.seedCredit(&org)
	s.seedPrivacy(&org)
	org.markers = []string{
		org.domainID, org.domainName, org.credentialID, org.email, org.endpointID, org.templateID, org.templateSlug, "Template body of " + tag, org.deliveryID, org.messageID,
		org.mailboxID, org.granteeID, org.aliasID, org.routeID, org.appPassword, org.dataRequest,
		org.mailSubject, org.mailSender, org.indexedMail, org.scheduleID, org.scheduleCopy,
		"ana@" + domain, "bob@" + domain, "Receipt " + tag,
		org.contactID, org.contactEmail, org.audienceID, org.importID,
		org.campaignID, org.campaignName, org.promoSlug, ":" + org.settingValue, ": " + org.settingValue,
		org.creditID, org.creditReason, `"` + org.creditAmount + `"`, `"balance":` + org.creditAmount,
		org.auditAction, org.exportID,
	}
	return org
}

// seedPrivacy records an audit event with a name of the organization's own and
// asks for a data export of it.
func (s *isolationStack) seedPrivacy(org *isolationOrg) {
	s.t.Helper()
	org.auditAction = "isolation.marker_" + strings.ToLower(org.label)
	_, err := s.auditLog.RecordEvent(s.t.Context(), identAuthed(org.key, &corev1.RecordEventRequest{
		Action: org.auditAction, ResultReason: "OK", IdempotencyKey: "audit-" + org.label,
	}))
	require.NoError(s.t, err)
	created, err := s.privacyExports.CreateExport(s.t.Context(), identAuthed(org.key, &corev1.CreateExportRequest{Subject: "organization"}))
	require.NoError(s.t, err)
	org.exportID = created.Msg.GetExport().GetId()
}

// seedWebhook creates an endpoint and queues one delivery to it.
func (s *isolationStack) seedWebhook(org isolationOrg, endpointURL string) (endpointID, deliveryID string) {
	s.t.Helper()
	ctx := s.t.Context()
	created, err := s.webhooks.CreateWebhookEndpoint(ctx, identAuthed(org.key, &corev1.CreateWebhookEndpointRequest{
		Url: endpointURL, Events: []string{"domain.verified"}, IdempotencyKey: "wh-" + org.label,
	}))
	require.NoError(s.t, err)
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	eventUUID, err := ids.NewUUID()
	require.NoError(s.t, err)
	require.NoError(s.t, webhook.NewFanout(ids, clk).Publish(ctx, s.store.Stores(), org.id, []model.OrgEvent{{
		ID: model.NewEventID(eventUUID), Type: model.WebhookDomainVerified, OccurredAt: identEpoch,
	}}))
	listed, err := s.webhooks.ListWebhookDeliveries(ctx, identAuthed(org.key, &corev1.ListWebhookDeliveriesRequest{EndpointId: created.Msg.GetEndpoint().GetId()}))
	require.NoError(s.t, err)
	require.Len(s.t, listed.Msg.GetDeliveries(), 1)
	return created.Msg.GetEndpoint().GetId(), listed.Msg.GetDeliveries()[0].GetId()
}

// seedContacts gives org a contact, a static audience holding it and a
// queued import job.
func (s *isolationStack) seedContacts(org *isolationOrg) {
	s.t.Helper()
	ctx := s.t.Context()
	key, tag := org.key, org.label
	org.contactEmail = "lead-" + strings.ToLower(tag) + "@leads.example"
	upserted, err := s.contacts.UpsertContact(ctx, identAuthed(key, &corev1.UpsertContactRequest{
		Email: org.contactEmail, Provenance: corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN,
		Consent: &corev1.Consent{Source: "signup_form", Time: timestamppb.New(identEpoch.Add(-time.Hour))}, IdempotencyKey: "contact-" + tag,
	}))
	require.NoError(s.t, err)
	org.contactID = upserted.Msg.GetContact().GetId()
	audience, err := s.contacts.UpsertAudience(ctx, identAuthed(key, &corev1.UpsertAudienceRequest{
		Name: "vips-" + tag, Kind: corev1.AudienceKind_AUDIENCE_KIND_STATIC, IdempotencyKey: "audience-" + tag,
	}))
	require.NoError(s.t, err)
	org.audienceID = audience.Msg.GetAudience().GetId()
	_, err = s.contacts.AddAudienceMembers(ctx, identAuthed(key, &corev1.AddAudienceMembersRequest{AudienceId: org.audienceID, ContactIds: []string{org.contactID}}))
	require.NoError(s.t, err)
	imported, err := s.contacts.ImportContacts(ctx, identAuthed(key, &corev1.ImportContactsRequest{
		Csv: []byte("email,consent_source,consent_at\nimported-" + strings.ToLower(tag) + "@leads.example,import,2026-11-01\n"), IdempotencyKey: "import-" + tag,
	}))
	require.NoError(s.t, err)
	org.importID = imported.Msg.GetJob().GetId()
}

// seedInbox enables inbound mail on the organization's domain and creates
// two mailboxes, an alias, a route, an app password, a share and a data
// request.
func (s *isolationStack) seedInbox(org *isolationOrg) {
	s.t.Helper()
	ctx := s.t.Context()
	key, domainID, tag := org.key, org.domainID, org.label
	_, err := s.inbox.UpdateInboundSettings(ctx, identAuthed(key, &corev1.UpdateInboundSettingsRequest{DomainId: domainID, Enabled: true}))
	require.NoError(s.t, err)
	ana, err := s.inbox.CreateMailbox(ctx, identAuthed(key, &corev1.CreateMailboxRequest{DomainId: domainID, LocalPart: "ana", IdempotencyKey: "ana-" + tag}))
	require.NoError(s.t, err)
	bob, err := s.inbox.CreateMailbox(ctx, identAuthed(key, &corev1.CreateMailboxRequest{DomainId: domainID, LocalPart: "bob", IdempotencyKey: "bob-" + tag}))
	require.NoError(s.t, err)
	org.mailboxID, org.granteeID = ana.Msg.GetMailbox().GetId(), bob.Msg.GetMailbox().GetId()

	alias, err := s.inbox.CreateAlias(ctx, identAuthed(key, &corev1.CreateAliasRequest{
		DomainId: domainID, LocalPart: "info", Targets: []string{"ana@" + org.domainName}, IdempotencyKey: "alias-" + tag,
	}))
	require.NoError(s.t, err)
	org.aliasID = alias.Msg.GetAlias().GetId()
	route, err := s.inbox.CreateInboundRoute(ctx, identAuthed(key, &corev1.CreateInboundRouteRequest{
		DomainId: domainID, MatchPattern: "reply+*", WebhookUrl: "https://hooks.acme.example/in-" + tag, IdempotencyKey: "route-" + tag,
	}))
	require.NoError(s.t, err)
	org.routeID = route.Msg.GetRoute().GetId()
	password, err := s.inbox.CreateAppPassword(ctx, identAuthed(key, &corev1.CreateAppPasswordRequest{
		DomainId: domainID, MailboxId: org.mailboxID, Label: "phone-" + tag, IdempotencyKey: "apw-" + tag,
	}))
	require.NoError(s.t, err)
	org.appPassword = password.Msg.GetAppPassword().GetId()
	_, err = s.inbox.PutMailboxShare(ctx, identAuthed(key, &corev1.PutMailboxShareRequest{
		DomainId: domainID, MailboxId: org.mailboxID, GranteeMailboxId: org.granteeID, Rights: corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ,
	}))
	require.NoError(s.t, err)
	request, err := s.inbox.CreateMailboxDataRequest(ctx, identAuthed(key, &corev1.CreateMailboxDataRequestRequest{
		DomainId: domainID, MailboxId: org.mailboxID, Kind: corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_EXPORT,
	}))
	require.NoError(s.t, err)
	org.dataRequest = request.Msg.GetRequest().GetId()
}

// seedMail indexes one received message in the organization's mailbox, so a
// search by another organization has something to leak.
func (s *isolationStack) seedMail(org *isolationOrg) {
	s.t.Helper()
	org.mailSubject = "Merger memo " + org.label
	org.mailSender = "leak-" + strings.ToLower(org.label) + "@sender.example"
	org.indexedMail = "indexed-" + strings.ToLower(org.label)
	require.NoError(s.t, s.mailIndex.Upsert(s.t.Context(), []search.Document{{
		Ref:     search.Ref{OrgID: string(org.id), MailboxID: org.mailboxID, MessageID: org.indexedMail},
		Folder:  "inbox",
		From:    search.Address{Name: "Sender " + org.label, Address: org.mailSender},
		Subject: org.mailSubject, Text: "the confidential merger terms", ReceivedAt: identEpoch, SizeBytes: 100,
	}}))
}

// invoke calls one unary RPC with key and returns the response message.
func invoke[Req, Res any](ctx context.Context, key string, call func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), msg *Req) (proto.Message, error) {
	res, err := call(ctx, identAuthed(key, msg))
	if err != nil {
		return nil, err
	}
	out, _ := any(res.Msg).(proto.Message)
	return out, nil
}

// seedCampaign gives org a draft campaign of its audience, with a marketing
// template of its own.
func (s *isolationStack) seedCampaign(org *isolationOrg) {
	s.t.Helper()
	ctx, tag := s.t.Context(), org.label
	org.promoSlug = "promo-" + strings.ToLower(tag)
	_, err := s.templates.UpsertTemplate(ctx, identAuthed(org.key, &corev1.UpsertTemplateRequest{
		Slug: org.promoSlug, Name: "Promo " + tag, Stream: corev1.Stream_STREAM_MARKETING, Subject: "Offer from " + tag,
		Html: "<p>Offer body of " + tag + "</p>", Publish: true, IdempotencyKey: "promo-" + tag,
	}))
	require.NoError(s.t, err)
	org.campaignName = "Campaign secret " + tag
	created, err := s.campaigns.CreateCampaign(ctx, identAuthed(org.key, &corev1.CreateCampaignRequest{
		Name: org.campaignName, DomainId: org.domainID, AudienceId: org.audienceID, TemplateSlug: org.promoSlug,
		From: "news@" + org.domainName, IdempotencyKey: "campaign-" + tag,
	}))
	require.NoError(s.t, err)
	org.campaignID = created.Msg.GetCampaign().GetId()
}

// seedSchedule creates a one-off schedule whose subject is a marker.
func (s *isolationStack) seedSchedule(org *isolationOrg) {
	s.t.Helper()
	org.scheduleCopy = "Scheduled secret " + org.label
	created, err := s.schedules.CreateSchedule(s.t.Context(), identAuthed(org.key, &corev1.CreateScheduleRequest{
		DomainId: org.domainID, Kind: corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF, RunTime: timestamppb.New(identEpoch.Add(24 * time.Hour)),
		Payload: &corev1.SchedulePayload{
			From: "news@" + org.domainName, Recipients: []*corev1.ScheduleRecipient{{Email: "sched-" + strings.ToLower(org.label) + "@example.org"}},
			Subject: org.scheduleCopy, Text: "later",
		},
		IdempotencyKey: "sched-" + org.label,
	}))
	require.NoError(s.t, err)
	org.scheduleID = created.Msg.GetSchedule().GetId()
}

// seedSetting gives org its own daily quota, a value the other organization
// does not have, so a leak of it shows in a response.
func (s *isolationStack) seedSetting(org *isolationOrg) {
	s.t.Helper()
	org.settingValue = strconv.Itoa(int(org.quota()))
	_, err := s.settings.UpdateSetting(s.t.Context(), identAuthed(org.key, &corev1.UpdateSettingRequest{
		Key: "sending.daily_quota", Value: structpb.NewNumberValue(org.quota()),
	}))
	require.NoError(s.t, err)
}

// seedCredit gives org a staff gift of an amount and a reason of its own.
func (s *isolationStack) seedCredit(org *isolationOrg) {
	s.t.Helper()
	amount := int64(7000 + 111*int(org.label[0]))
	org.creditReason = "Isolation gift " + org.label
	org.creditAmount = strconv.FormatInt(amount, 10)
	entry, _, err := s.creditSvc.Grant(s.t.Context(), settings.Staff{ID: "staff_iso", Role: settings.StaffAdmin}, credits.GrantInput{
		OrgID: org.id, Amount: amount, Reason: org.creditReason, Ticket: "ISO-1", IdempotencyKey: "iso-" + org.label,
	})
	require.NoError(s.t, err)
	org.creditID = string(entry.ID)
}

// quota is the daily quota seeded for the organization.
func (org isolationOrg) quota() float64 { return float64(600 + int(org.label[0])) }

// isolationPlans sells one plan, starter, for card payments.
const isolationPlans = `
version: 1
default_plan: free
restricted_plan: restricted
plans:
  free: {daily_sends: 100, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 10, max_body_retention_days: 30}
  restricted: {daily_sends: 5, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 1, max_body_retention_days: 30}
  starter:
    daily_sends: 1000
    mailboxes: 5
    storage_bytes: 1048576
    mcp_hourly_budget: 50
    max_body_retention_days: 60
    prices_cents: {monthly: 2900}
`

// newIsolationBilling builds the billing service over the identity stack's
// store with the memory billing driver; each organization has a customer of
// its own, so a page opened for one names that customer and no other.
func newIsolationBilling(t *testing.T, ident *identStack, clk *clock.Manual, ids *idgen.Generator, ledger billingaccount.CreditLedger) *billingaccount.Service {
	t.Helper()
	stores := ident.store.Stores()
	plans, err := plan.Parse([]byte(isolationPlans))
	require.NoError(t, err)
	recorder := audit.NewRecorder(ids, clk)
	catalog, err := settings.New(settings.Deps{Settings: stores.Settings, Orgs: stores.Organizations, Tx: ident.store, Audit: recorder, Clock: clk, Plans: plans})
	require.NoError(t, err)
	orgs, err := organization.New(organization.Deps{Tx: ident.store, Audit: recorder, Clock: clk, Plans: plans, Invalidator: organization.Invalidators{catalog}})
	require.NoError(t, err)
	service, err := billingaccount.New(billingaccount.Deps{
		Provider: memory.New(), Store: stores.Billing, Orgs: stores.Organizations, Tx: ident.store, Audit: recorder,
		Plans: plans, PlanSetter: orgs, Settings: catalog, Credits: ledger, Clock: clk,
	}, billingaccount.Config{ReturnURL: "https://console.example/billing"})
	require.NoError(t, err)
	return service
}
