package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/httpapi"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// TestCampaignOneClickUnsubscribeEndToEnd is the Gmail one-click exit of
// Phase 6, end to end through the real wiring: a campaign is created and
// scheduled, the scheduler claims and executes its run, the fan-out sends the
// message through the normal send path and the (fake) KumoMTA receives the
// bytes, the List-Unsubscribe headers of those bytes are what a mailbox
// provider reads, and the one-click POST to the URL in the header, through the
// edge role, unsubscribes the contact and suppresses the address on the
// marketing stream. A second campaign to the same audience then skips the
// person.
func TestCampaignOneClickUnsubscribeEndToEnd(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var injected []string // raw messages KumoMTA received
	kumo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		injected = append(injected, in.Content)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	t.Cleanup(kumo.Close)

	cfg := edgeConfig()
	cfg.DispatchDriver, cfg.TransportDriver, cfg.KumoMTAURL = "inline", "kumomta", kumo.URL
	cfg.VERPSecrets, cfg.WorkerToken, cfg.KumoMTATimeout = verpSecret, testWorkerToken, 5*time.Second
	cfg.SchedulerToken = testSchedulerToken
	core, _ := wired(t, cfg)
	log := logging.New(io.Discard, logging.Options{})
	require.NoError(t, core.Seed(t.Context(), cfg, log))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	stop := core.Start(t.Context(), log)
	t.Cleanup(func() { require.NoError(t, stop(t.Context())) })

	contacts := corev1connect.NewContactServiceClient(srv.Client(), srv.URL)
	templates := corev1connect.NewTemplateServiceClient(srv.Client(), srv.URL)
	campaigns := corev1connect.NewCampaignServiceClient(srv.Client(), srv.URL)
	suppressions := corev1connect.NewSuppressionServiceClient(srv.Client(), srv.URL)

	const reader = "reader@example.org"
	upserted, err := contacts.UpsertContact(t.Context(), bearer(&corev1.UpsertContactRequest{
		Email: reader, Provenance: corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN,
		Consent: &corev1.Consent{Source: "signup_form", Time: timestamppb.New(time.Now().Add(-time.Hour))}, IdempotencyKey: "contact-1",
	}))
	require.NoError(t, err)
	require.Equal(t, corev1.ContactStatus_CONTACT_STATUS_SUBSCRIBED, upserted.Msg.GetContact().GetStatus())
	audience, err := contacts.UpsertAudience(t.Context(), bearer(&corev1.UpsertAudienceRequest{
		Name: "readers", Kind: corev1.AudienceKind_AUDIENCE_KIND_STATIC, IdempotencyKey: "audience-1",
	}))
	require.NoError(t, err)
	audienceID := audience.Msg.GetAudience().GetId()
	_, err = contacts.AddAudienceMembers(t.Context(), bearer(&corev1.AddAudienceMembersRequest{
		AudienceId: audienceID, ContactIds: []string{upserted.Msg.GetContact().GetId()},
	}))
	require.NoError(t, err)
	_, err = templates.UpsertTemplate(t.Context(), bearer(&corev1.UpsertTemplateRequest{
		Slug: "promo", Name: "Promo", Stream: corev1.Stream_STREAM_MARKETING, Subject: "December offer",
		Html: "<p>Twenty percent off</p>", Publish: true, IdempotencyKey: "template-1",
	}))
	require.NoError(t, err)

	runCampaign := func(key string) string {
		t.Helper()
		created, err := campaigns.CreateCampaign(t.Context(), bearer(&corev1.CreateCampaignRequest{
			Name: "December " + key, DomainId: seedDomainID(t, srv), AudienceId: audienceID, TemplateSlug: "promo",
			From: "News <news@acme.test>", IdempotencyKey: key,
		}))
		require.NoError(t, err)
		id := created.Msg.GetCampaign().GetId()
		_, err = campaigns.ScheduleCampaign(t.Context(), bearer(&corev1.ScheduleCampaignRequest{Id: id}))
		require.NoError(t, err)
		runDueSchedules(t, srv)
		return id
	}

	first := runCampaign("campaign-1")
	got, err := campaigns.GetCampaign(t.Context(), bearer(&corev1.GetCampaignRequest{Id: first}))
	require.NoError(t, err)
	require.Equal(t, corev1.CampaignStatus_CAMPAIGN_STATUS_COMPLETED, got.Msg.GetCampaign().GetStatus())
	assert.Equal(t, int64(1), got.Msg.GetCampaign().GetCounts().GetSent())

	var raw string
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(injected) == 1 {
			raw = injected[0]
		}
		return raw != ""
	}, 10*time.Second, 10*time.Millisecond, "the campaign message reaches KumoMTA")
	parsed, err := mail.ReadMessage(strings.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, "List-Unsubscribe=One-Click", parsed.Header.Get("List-Unsubscribe-Post"))
	link := regexp.MustCompile(`<(https?://[^>]+/u/[^>]+)>`).FindStringSubmatch(parsed.Header.Get("List-Unsubscribe"))
	require.Len(t, link, 2, "List-Unsubscribe carries the https one-click URL: %q", parsed.Header.Get("List-Unsubscribe"))

	edge, err := httpapi.NewEdge(httpapi.EdgeOptions{
		CoreURL: srv.URL, Token: testEdgeToken, UnsubscribeHost: "unsub.localhost", HTTPClient: srv.Client(), Logger: log,
	})
	require.NoError(t, err)
	post := httptest.NewRequestWithContext(t.Context(), http.MethodPost, link[1], strings.NewReader(parsed.Header.Get("List-Unsubscribe-Post")))
	post.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	edge.ServeHTTP(response, post)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())

	contact, err := contacts.GetContact(t.Context(), bearer(&corev1.GetContactRequest{ContactId: upserted.Msg.GetContact().GetId()}))
	require.NoError(t, err)
	assert.Equal(t, corev1.ContactStatus_CONTACT_STATUS_UNSUBSCRIBED, contact.Msg.GetContact().GetStatus(), "the contact is unsubscribed")
	checked, err := suppressions.CheckSuppression(t.Context(), bearer(&corev1.CheckSuppressionRequest{Email: reader, Stream: corev1.Stream_STREAM_MARKETING}))
	require.NoError(t, err)
	assert.True(t, checked.Msg.GetSuppressed(), "the address is suppressed on the marketing stream")

	second := runCampaign("campaign-2")
	again, err := campaigns.GetCampaign(t.Context(), bearer(&corev1.GetCampaignRequest{Id: second}))
	require.NoError(t, err)
	assert.Equal(t, corev1.CampaignStatus_CAMPAIGN_STATUS_COMPLETED, again.Msg.GetCampaign().GetStatus())
	assert.Zero(t, again.Msg.GetCampaign().GetCounts().GetSent(), "the next campaign does not mail the person who unsubscribed")
	mu.Lock()
	defer mu.Unlock()
	assert.Len(t, injected, 1, "nothing more reached KumoMTA")
}

// seedDomainID returns the ID of the seeded sending domain.
func seedDomainID(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	listed, err := corev1connect.NewDomainServiceClient(srv.Client(), srv.URL).ListDomains(t.Context(), bearer(&corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	require.NotEmpty(t, listed.Msg.GetDomains())
	return listed.Msg.GetDomains()[0].GetId()
}

// runDueSchedules does what concord-scheduler does: claim what is due and
// execute each claimed run.
func runDueSchedules(t *testing.T, srv *httptest.Server) {
	t.Helper()
	scheduler := corev1connect.NewSchedulerServiceClient(srv.Client(), srv.URL)
	withToken := func(req *connect.Request[corev1.ClaimDueSchedulesRequest]) *connect.Request[corev1.ClaimDueSchedulesRequest] {
		authn.SetBearerToken(req.Header(), testSchedulerToken)
		return req
	}
	claimed, err := scheduler.ClaimDueSchedules(t.Context(), withToken(connect.NewRequest(&corev1.ClaimDueSchedulesRequest{Limit: 10})))
	require.NoError(t, err)
	require.NotEmpty(t, claimed.Msg.GetClaims(), "the campaign's schedule is due")
	for _, claim := range claimed.Msg.GetClaims() {
		req := connect.NewRequest(&corev1.ExecuteScheduleRunRequest{
			OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch(),
		})
		authn.SetBearerToken(req.Header(), testSchedulerToken)
		_, err := scheduler.ExecuteScheduleRun(t.Context(), req)
		require.NoError(t, err)
	}
}
