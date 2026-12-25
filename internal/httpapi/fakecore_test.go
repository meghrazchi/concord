package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
)

const testKey = "concord_live_abcdefghijkl_abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwx"

var fixedTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// recorded is one RPC the fake core received.
type recorded struct {
	method string
	auth   string
	reqID  string
	msg    proto.Message
	// session and org are the console session and organization the adapter
	// forwarded (X-Concord-Session, X-Concord-Org).
	session, org string
}

// fakeCore implements every core service the REST adapter calls.
type fakeCore struct {
	corev1connect.UnimplementedMessageServiceHandler
	corev1connect.UnimplementedDomainServiceHandler
	corev1connect.UnimplementedSuppressionServiceHandler
	corev1connect.UnimplementedCredentialServiceHandler
	corev1connect.UnimplementedWebhookServiceHandler
	corev1connect.UnimplementedUsageServiceHandler
	corev1connect.UnimplementedBillingServiceHandler
	corev1connect.UnimplementedCreditServiceHandler
	corev1connect.UnimplementedReputationServiceHandler
	corev1connect.UnimplementedDNSProviderServiceHandler
	corev1connect.UnimplementedFeedbackServiceHandler
	corev1connect.UnimplementedInboxServiceHandler
	corev1connect.UnimplementedScheduleServiceHandler
	corev1connect.UnimplementedCampaignServiceHandler
	corev1connect.UnimplementedSettingsServiceHandler
	corev1connect.UnimplementedContactServiceHandler
	corev1connect.UnimplementedTemplateServiceHandler

	mu    sync.Mutex
	calls []recorded
	fail  error // returned by every RPC when set
	next  string

	suppressed bool
}

func (f *fakeCore) record(method string, h http.Header, msg proto.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, recorded{method, h.Get("Authorization"), h.Get("X-Request-Id"), msg, h.Get("X-Concord-Session"), h.Get("X-Concord-Org")})
	return f.fail
}

func (f *fakeCore) last() recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return recorded{}
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeCore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeCore) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

func (f *fakeCore) page() *corev1.PageResponse { return &corev1.PageResponse{NextPageToken: f.next} }

// testBIMINotice is the BIMI notice the fake core puts on every plan.
const testBIMINotice = "BIMI is withheld from the plan: DMARC is not enforced."

func testDomain() *corev1.Domain {
	return &corev1.Domain{
		Id: "dom_1", Name: "example.com", Status: corev1.DomainStatus_DOMAIN_STATUS_DEGRADED_DNS,
		DkimMode: corev1.DKIMMode_DKIM_MODE_DELEGATED, CreateTime: timestamppb.New(fixedTime),
		BimiLogoUrl: "https://brand.example.com/logo.svg",
	}
}

func testRecord() *corev1.DNSRecord {
	return &corev1.DNSRecord{
		Purpose: corev1.DNSRecordPurpose_DNS_RECORD_PURPOSE_DKIM, Type: corev1.DNSRecordType_DNS_RECORD_TYPE_CNAME,
		Name: "s._domainkey.example.com", Value: "v", Ttl: 300, Required: true,
	}
}

func testSuppression() *corev1.Suppression {
	return &corev1.Suppression{
		Id: "sup_1", Email: "a@example.org", Reason: corev1.SuppressionReason_SUPPRESSION_REASON_HARD_BOUNCE,
		Stream: corev1.Stream_STREAM_MARKETING, CreateTime: timestamppb.New(fixedTime),
	}
}

func testCredential() *corev1.Credential {
	return &corev1.Credential{
		Id: "cred_1", Name: "ci", Kind: corev1.CredentialKind_CREDENTIAL_KIND_LIVE, Prefix: "concord_live_abcdefghijkl",
		Scopes: []string{"send:tx"}, CreateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) SendMessage(_ context.Context, r *connect.Request[corev1.SendMessageRequest]) (*connect.Response[corev1.SendMessageResponse], error) {
	if err := f.record("SendMessage", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.SendMessageResponse{MessageId: "msg_1", Recipients: []*corev1.RecipientResult{
		{Email: "ok@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED},
		{Email: "bad@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_SUPPRESSED, Reason: "SUPPRESSED"},
		{Email: "rej@example.org", Status: corev1.RecipientStatus_RECIPIENT_STATUS_REJECTED},
	}}), nil
}

func (f *fakeCore) GetMessage(_ context.Context, r *connect.Request[corev1.GetMessageRequest]) (*connect.Response[corev1.GetMessageResponse], error) {
	if err := f.record("GetMessage", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetMessageResponse{Message: &corev1.Message{
		Id: r.Msg.GetMessageId(), Stream: corev1.Stream_STREAM_TRANSACTIONAL, From: "a@example.com", SizeBytes: 42,
		CreateTime: timestamppb.New(fixedTime),
		Recipients: []*corev1.Recipient{
			{Email: "b@example.org", Type: corev1.RecipientType_RECIPIENT_TYPE_TO, Status: corev1.RecipientStatus_RECIPIENT_STATUS_DELIVERED, LastSmtpCode: 250, LastEventTime: timestamppb.New(fixedTime)},
			{Email: "c@example.org", Type: corev1.RecipientType_RECIPIENT_TYPE_CC, Status: corev1.RecipientStatus_RECIPIENT_STATUS_QUEUED},
		},
	}}), nil
}

func (f *fakeCore) ListMessageEvents(_ context.Context, r *connect.Request[corev1.ListMessageEventsRequest]) (*connect.Response[corev1.ListMessageEventsResponse], error) {
	if err := f.record("ListMessageEvents", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMessageEventsResponse{
		Events: []*corev1.MessageEvent{
			{Id: "evt_1", Type: corev1.EventType_EVENT_TYPE_DELIVERED, Recipient: "b@example.org", SmtpCode: 250, Detail: "ok", OccurTime: timestamppb.New(fixedTime)},
			{Id: "evt_2", Type: corev1.EventType_EVENT_TYPE_QUEUED},
		},
		Page: f.page(),
	}), nil
}

func (f *fakeCore) CreateDomain(_ context.Context, r *connect.Request[corev1.CreateDomainRequest]) (*connect.Response[corev1.CreateDomainResponse], error) {
	if err := f.record("CreateDomain", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateDomainResponse{Domain: testDomain(), Records: []*corev1.DNSRecord{testRecord()}}), nil
}

func (f *fakeCore) GetDomain(_ context.Context, r *connect.Request[corev1.GetDomainRequest]) (*connect.Response[corev1.GetDomainResponse], error) {
	if err := f.record("GetDomain", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetDomainResponse{Domain: testDomain()}), nil
}

func (f *fakeCore) ListDomains(_ context.Context, r *connect.Request[corev1.ListDomainsRequest]) (*connect.Response[corev1.ListDomainsResponse], error) {
	if err := f.record("ListDomains", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListDomainsResponse{Domains: []*corev1.Domain{testDomain()}, Page: f.page()}), nil
}

func (f *fakeCore) GetDNSPlan(_ context.Context, r *connect.Request[corev1.GetDNSPlanRequest]) (*connect.Response[corev1.GetDNSPlanResponse], error) {
	if err := f.record("GetDNSPlan", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetDNSPlanResponse{Domain: testDomain(), Records: []*corev1.DNSRecord{testRecord()}, BimiNotice: testBIMINotice}), nil
}

func (f *fakeCore) VerifyDomain(_ context.Context, r *connect.Request[corev1.VerifyDomainRequest]) (*connect.Response[corev1.VerifyDomainResponse], error) {
	if err := f.record("VerifyDomain", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.VerifyDomainResponse{Domain: testDomain(), Checks: []*corev1.DNSRecordCheck{
		{Record: testRecord(), Status: corev1.DNSCheckStatus_DNS_CHECK_STATUS_MISMATCH, ObservedValues: []string{"x"}, Fix: "fix it", CheckTime: timestamppb.New(fixedTime)},
		{Record: testRecord(), Status: corev1.DNSCheckStatus_DNS_CHECK_STATUS_MISSING},
	}}), nil
}

func (f *fakeCore) RotateDKIM(_ context.Context, r *connect.Request[corev1.RotateDKIMRequest]) (*connect.Response[corev1.RotateDKIMResponse], error) {
	if err := f.record("RotateDKIM", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RotateDKIMResponse{
		Domain: testDomain(),
		Keys: []*corev1.DKIMKey{
			{
				Selector: "c202601", Algorithm: "rsa-sha256", Status: corev1.DKIMKeyStatus_DKIM_KEY_STATUS_ACTIVE,
				CreateTime: timestamppb.New(fixedTime), ActivateTime: timestamppb.New(fixedTime),
			},
			{Selector: "c20260102", Algorithm: "rsa-sha256", Status: corev1.DKIMKeyStatus_DKIM_KEY_STATUS_PENDING, CreateTime: timestamppb.New(fixedTime)},
		},
		Records: []*corev1.DNSRecord{testRecord()},
	}), nil
}

func (f *fakeCore) OpenDomainDispute(_ context.Context, r *connect.Request[corev1.OpenDomainDisputeRequest]) (*connect.Response[corev1.OpenDomainDisputeResponse], error) {
	if err := f.record("OpenDomainDispute", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.OpenDomainDisputeResponse{
		Dispute: &corev1.DomainDispute{
			Id: "dsp_1", Name: r.Msg.GetName(), Status: corev1.DomainDisputeStatus_DOMAIN_DISPUTE_STATUS_OPEN, CreateTime: timestamppb.New(fixedTime),
		},
		Record: testRecord(),
	}), nil
}

func (f *fakeCore) CheckSuppression(_ context.Context, r *connect.Request[corev1.CheckSuppressionRequest]) (*connect.Response[corev1.CheckSuppressionResponse], error) {
	if err := f.record("CheckSuppression", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	if !f.suppressed {
		return connect.NewResponse(&corev1.CheckSuppressionResponse{}), nil
	}
	return connect.NewResponse(&corev1.CheckSuppressionResponse{Suppressed: true, Suppression: testSuppression()}), nil
}

func (f *fakeCore) AddSuppression(_ context.Context, r *connect.Request[corev1.AddSuppressionRequest]) (*connect.Response[corev1.AddSuppressionResponse], error) {
	if err := f.record("AddSuppression", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.AddSuppressionResponse{Suppression: testSuppression()}), nil
}

func (f *fakeCore) RemoveSuppression(_ context.Context, r *connect.Request[corev1.RemoveSuppressionRequest]) (*connect.Response[corev1.RemoveSuppressionResponse], error) {
	if err := f.record("RemoveSuppression", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.RemoveSuppressionResponse{}), nil
}

func (f *fakeCore) ListSuppressions(_ context.Context, r *connect.Request[corev1.ListSuppressionsRequest]) (*connect.Response[corev1.ListSuppressionsResponse], error) {
	if err := f.record("ListSuppressions", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	other := testSuppression()
	other.Id, other.Stream = "sup_2", corev1.Stream_STREAM_TRANSACTIONAL
	return connect.NewResponse(&corev1.ListSuppressionsResponse{Suppressions: []*corev1.Suppression{testSuppression(), other}, Page: f.page()}), nil
}

func (f *fakeCore) CreateCredential(_ context.Context, r *connect.Request[corev1.CreateCredentialRequest]) (*connect.Response[corev1.CreateCredentialResponse], error) {
	if err := f.record("CreateCredential", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateCredentialResponse{Credential: testCredential(), Secret: testKey}), nil
}

func (f *fakeCore) ListCredentials(_ context.Context, r *connect.Request[corev1.ListCredentialsRequest]) (*connect.Response[corev1.ListCredentialsResponse], error) {
	if err := f.record("ListCredentials", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListCredentialsResponse{Credentials: []*corev1.Credential{testCredential()}, Page: f.page()}), nil
}

func (f *fakeCore) RevokeCredential(_ context.Context, r *connect.Request[corev1.RevokeCredentialRequest]) (*connect.Response[corev1.RevokeCredentialResponse], error) {
	if err := f.record("RevokeCredential", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	c := testCredential()
	c.RevokeTime = timestamppb.New(fixedTime)
	return connect.NewResponse(&corev1.RevokeCredentialResponse{Credential: c}), nil
}

func testWebhookEndpoint() *corev1.WebhookEndpoint {
	return &corev1.WebhookEndpoint{
		Id: "whk_1", Url: "https://hooks.example.com/concord", Events: []string{"email.delivered"}, Active: true,
		CreateTime: timestamppb.New(fixedTime),
	}
}

func testWebhookDelivery() *corev1.WebhookDelivery {
	return &corev1.WebhookDelivery{
		Id: "whd_1", EndpointId: "whk_1", EventId: "evt_1", EventType: "email.delivered",
		Status: corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_RETRYING, Attempts: 2, LastHttpCode: 503,
		NextRetryTime: timestamppb.New(fixedTime), CreateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) CreateWebhookEndpoint(_ context.Context, r *connect.Request[corev1.CreateWebhookEndpointRequest]) (*connect.Response[corev1.CreateWebhookEndpointResponse], error) {
	if err := f.record("CreateWebhookEndpoint", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateWebhookEndpointResponse{Endpoint: testWebhookEndpoint(), SigningSecret: "whsec_test"}), nil
}

func (f *fakeCore) ListWebhookEndpoints(_ context.Context, r *connect.Request[corev1.ListWebhookEndpointsRequest]) (*connect.Response[corev1.ListWebhookEndpointsResponse], error) {
	if err := f.record("ListWebhookEndpoints", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListWebhookEndpointsResponse{Endpoints: []*corev1.WebhookEndpoint{testWebhookEndpoint(), {Id: "whk_2"}}, Page: f.page()}), nil
}

func (f *fakeCore) DeleteWebhookEndpoint(_ context.Context, r *connect.Request[corev1.DeleteWebhookEndpointRequest]) (*connect.Response[corev1.DeleteWebhookEndpointResponse], error) {
	if err := f.record("DeleteWebhookEndpoint", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteWebhookEndpointResponse{}), nil
}

func (f *fakeCore) ListWebhookDeliveries(_ context.Context, r *connect.Request[corev1.ListWebhookDeliveriesRequest]) (*connect.Response[corev1.ListWebhookDeliveriesResponse], error) {
	if err := f.record("ListWebhookDeliveries", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListWebhookDeliveriesResponse{
		Deliveries: []*corev1.WebhookDelivery{testWebhookDelivery(), {Id: "whd_2", Status: corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DELIVERED}},
		Page:       f.page(),
	}), nil
}

func (f *fakeCore) ReplayWebhookDelivery(_ context.Context, r *connect.Request[corev1.ReplayWebhookDeliveryRequest]) (*connect.Response[corev1.ReplayWebhookDeliveryResponse], error) {
	if err := f.record("ReplayWebhookDelivery", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	d := testWebhookDelivery()
	d.Id, d.Status, d.Attempts, d.LastHttpCode = "whd_3", corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING, 0, 0
	return connect.NewResponse(&corev1.ReplayWebhookDeliveryResponse{Delivery: d}), nil
}

// newFakeCore starts the fake core and returns it with its URL.
func newFakeCore(t *testing.T) (*fakeCore, string) {
	t.Helper()
	core := &fakeCore{}
	mux := http.NewServeMux()
	for _, mount := range []func() (string, http.Handler){
		func() (string, http.Handler) { return corev1connect.NewMessageServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewDomainServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewSuppressionServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewCredentialServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewWebhookServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewUsageServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewBillingServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewCreditServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewReputationServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewDNSProviderServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewFeedbackServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewInboxServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewScheduleServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewCampaignServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewSettingsServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewContactServiceHandler(core) },
		func() (string, http.Handler) { return corev1connect.NewTemplateServiceHandler(core) },
	} {
		p, h := mount()
		mux.Handle(p, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return core, srv.URL
}

// newAPI builds the adapter against a fresh fake core.
func newAPI(t *testing.T, mutate func(*httpapi.Options)) (*httpapi.API, *fakeCore) {
	t.Helper()
	f, url := newFakeCore(t)
	opts := httpapi.Options{CoreURL: url, RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000}}
	if mutate != nil {
		mutate(&opts)
	}
	api, err := httpapi.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return api, f
}

func (f *fakeCore) CreateCheckoutSession(_ context.Context, r *connect.Request[corev1.CreateCheckoutSessionRequest]) (*connect.Response[corev1.CreateCheckoutSessionResponse], error) {
	if err := f.record("CreateCheckoutSession", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreateCheckoutSessionResponse{Url: "https://pay.example/checkout/" + r.Msg.GetPlan()}), nil
}

func (f *fakeCore) CreatePortalSession(_ context.Context, r *connect.Request[corev1.CreatePortalSessionRequest]) (*connect.Response[corev1.CreatePortalSessionResponse], error) {
	if err := f.record("CreatePortalSession", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.CreatePortalSessionResponse{Url: "https://pay.example/portal"}), nil
}

func (f *fakeCore) GetPlanLimits(_ context.Context, r *connect.Request[corev1.GetPlanLimitsRequest]) (*connect.Response[corev1.GetPlanLimitsResponse], error) {
	if err := f.record("GetPlanLimits", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetPlanLimitsResponse{
		Plan: "starter", Limits: &corev1.PlanLimits{DailySends: 2000, Mailboxes: 10},
		AcceptedToday: 131, AcceptedMonthToDate: 4200, MailboxesUsed: 3,
	}), nil
}

func (f *fakeCore) GetUsage(_ context.Context, r *connect.Request[corev1.GetUsageRequest]) (*connect.Response[corev1.GetUsageResponse], error) {
	if err := f.record("GetUsage", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	day := &corev1.UsageCounters{Messages: 2, Accepted: 5, SizeBytes: 300, Delivered: 4, Bounced: 1}
	return connect.NewResponse(&corev1.GetUsageResponse{
		StartDate: "2026-11-07", EndDate: "2026-12-06",
		Days:   []*corev1.UsageDay{{Date: "2026-12-01", Stream: corev1.Stream_STREAM_TRANSACTIONAL, Counters: day}},
		Totals: day,
	}), nil
}
