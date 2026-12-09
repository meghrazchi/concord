package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var reportsToken = strings.Repeat("r", 40)

const fbDomain = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A"

type fakeFeedback struct {
	principals []model.Principal
	days       []int
	ingested   []string
	res        feedback.Result
	err        error
}

func (f *fakeFeedback) DMARCSummary(_ context.Context, p model.Principal, _ model.DomainID, days int) (feedback.DMARCSummary, error) {
	f.principals, f.days = append(f.principals, p), append(f.days, days)
	day := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	row := model.DMARCRow{SourceIP: netip.MustParseAddr("192.0.2.10"), Messages: 10, DKIMPass: 8, SPFPass: 9, DMARCPass: 9, None: 10}
	return feedback.DMARCSummary{
		DomainName: "acme.example", Total: row, Reports: 2, Reporters: []string{"google.com"},
		Days: []feedback.DMARCDay{{Day: day, Total: row, Sources: []feedback.DMARCSource{{Row: row, Platform: true}}}},
	}, f.err
}

func (f *fakeFeedback) TLSSummary(_ context.Context, p model.Principal, _ model.DomainID, days int) (feedback.TLSSummary, error) {
	f.principals, f.days = append(f.principals, p), append(f.days, days)
	day := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	return feedback.TLSSummary{
		DomainName: "acme.example", Successful: 100, Failed: 3, Reports: 1, Reporters: []string{"Google Inc."},
		Days: []feedback.TLSDay{{Day: day, Successful: 100, Failed: 3, Results: []model.TLSRow{
			{PolicyType: "sts", ResultType: "certificate-expired", Sessions: 3},
		}}},
	}, f.err
}

func (f *fakeFeedback) Ingest(_ context.Context, recipient string, _ []byte) (feedback.Result, error) {
	f.ingested = append(f.ingested, recipient)
	return f.res, f.err
}

type feedbackClients struct {
	read   corev1connect.FeedbackServiceClient
	ingest corev1connect.FeedbackIngestServiceClient
}

func newFeedbackServer(t *testing.T, uc *fakeFeedback, scopes ...model.Scope) feedbackClients {
	t.Helper()
	reports, err := rpc.NewServiceToken(rpc.ReportsService, reportsToken)
	require.NoError(t, err)
	worker, err := rpc.NewServiceToken(rpc.WorkerService, workerToken)
	require.NoError(t, err)
	h := rpc.NewFeedbackHandler(uc, nil)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: identStubAuth{p: model.Principal{OrgID: delivOrg, CredentialID: "key_1", Scopes: scopes}},
		Delivery:      rpc.NewDeliveryHandler(&fakeDeliverer{}, nil), ServiceAuthenticator: worker,
		Feedback: h, FeedbackIngest: h, ReportsAuthenticator: reports,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return feedbackClients{
		read:   corev1connect.NewFeedbackServiceClient(srv.Client(), srv.URL),
		ingest: corev1connect.NewFeedbackIngestServiceClient(srv.Client(), srv.URL),
	}
}

func bearer[T any](token string, m *T) *connect.Request[T] {
	req := connect.NewRequest(m)
	if token != "" {
		authn.SetBearerToken(req.Header(), token)
	}
	return req
}

func TestFeedbackSummaries(t *testing.T) {
	t.Parallel()
	feedbackService := &fakeFeedback{}
	client := newFeedbackServer(t, feedbackService, model.ScopeAnalyticsRead)
	ctx := t.Context()
	d, err := client.read.GetDMARCSummary(ctx, bearer("key", &corev1.GetDMARCSummaryRequest{DomainId: fbDomain, Days: 7}))
	require.NoError(t, err)
	m := d.Msg
	assert.Equal(t, "acme.example", m.GetDomainName())
	assert.Equal(t, int64(2), m.GetReports())
	assert.Equal(t, []string{"google.com"}, m.GetReporters())
	assert.Equal(t, int64(1), m.GetTotal().GetDmarcFail())
	require.Len(t, m.GetDays(), 1)
	src := m.GetDays()[0].GetSources()[0]
	assert.Equal(t, "192.0.2.10", src.GetSourceIp())
	assert.True(t, src.GetPlatformIp())
	assert.Equal(t, int64(10), src.GetCounts().GetDispositionNone())
	assert.Equal(t, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC), m.GetDays()[0].GetDay().AsTime())

	tl, err := client.read.GetTLSReportSummary(ctx, bearer("key", &corev1.GetTLSReportSummaryRequest{DomainId: fbDomain}))
	require.NoError(t, err)
	assert.Equal(t, int64(3), tl.Msg.GetFailedSessions())
	require.Len(t, tl.Msg.GetDays(), 1)
	assert.Equal(t, "certificate-expired", tl.Msg.GetDays()[0].GetResults()[0].GetResultType())
	assert.Equal(t, []int{7, 0}, feedbackService.days)
	for _, p := range feedbackService.principals {
		assert.Equal(t, model.OrgID(delivOrg), p.OrgID, "the organization comes from the credential")
	}
}

func TestFeedbackSummariesRequireAnalyticsRead(t *testing.T) {
	t.Parallel()
	uc := &fakeFeedback{}
	client := newFeedbackServer(t, uc, model.ScopeSendTx)
	_, err := client.read.GetDMARCSummary(t.Context(), bearer("key", &corev1.GetDMARCSummaryRequest{DomainId: fbDomain}))
	requireReason(t, err, reason.UnauthorizedScope)
	_, err = client.read.GetTLSReportSummary(t.Context(), bearer("key", &corev1.GetTLSReportSummaryRequest{DomainId: fbDomain}))
	requireReason(t, err, reason.UnauthorizedScope)
	assert.Empty(t, uc.principals)

	uc.err = model.ErrNotFound
	client = newFeedbackServer(t, uc, model.ScopeAnalyticsRead)
	_, err = client.read.GetDMARCSummary(t.Context(), bearer("key", &corev1.GetDMARCSummaryRequest{DomainId: fbDomain}))
	requireReason(t, err, reason.NotFound)
	_, err = client.read.GetTLSReportSummary(t.Context(), bearer("key", &corev1.GetTLSReportSummaryRequest{DomainId: fbDomain}))
	requireReason(t, err, reason.NotFound)
}

func TestIngestReport(t *testing.T) {
	t.Parallel()
	for outcome, want := range map[model.FeedbackIngest]corev1.IngestOutcome{
		model.IngestStored:    corev1.IngestOutcome_INGEST_OUTCOME_STORED,
		model.IngestDuplicate: corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE,
		model.IngestDropped:   corev1.IngestOutcome_INGEST_OUTCOME_DROPPED,
	} {
		uc := &fakeFeedback{res: feedback.Result{Outcome: outcome, Kind: model.ReportDMARC}}
		c := newFeedbackServer(t, uc)
		res, err := c.ingest.IngestReport(t.Context(), bearer(reportsToken, &corev1.IngestReportRequest{Recipient: "dmarc+x@y", Data: []byte("<feedback/>")}))
		require.NoError(t, err)
		assert.Equal(t, want, res.Msg.GetOutcome())
		assert.Equal(t, "dmarc", res.Msg.GetKind())
		assert.Equal(t, []string{"dmarc+x@y"}, uc.ingested)
	}
	uc := &fakeFeedback{err: model.Invalid("report", "is malformed")}
	c := newFeedbackServer(t, uc)
	_, err := c.ingest.IngestReport(t.Context(), bearer(reportsToken, &corev1.IngestReportRequest{Recipient: "dmarc+x@y"}))
	requireReason(t, err, reason.InvalidArgument)
}

func TestIngestReportAuthentication(t *testing.T) {
	t.Parallel()
	feedbackService := &fakeFeedback{}
	c := newFeedbackServer(t, feedbackService, model.AllScopes()...)
	key, err := authn.Generate(authn.KindLive)
	require.NoError(t, err)
	for name, token := range map[string]string{
		"no credential": "",
		"tenant key":    key.Reveal(),
		"worker token":  workerToken,
		"token prefix":  reportsToken[:32],
	} {
		_, err := c.ingest.IngestReport(t.Context(), bearer(token, &corev1.IngestReportRequest{Recipient: "dmarc+x@y"}))
		requireReason(t, err, reason.Unauthenticated)
		assert.Empty(t, feedbackService.ingested, name)
	}
}

func TestIngestReportHandlerRequiresReportsService(t *testing.T) {
	t.Parallel()
	uc := &fakeFeedback{}
	h := rpc.NewFeedbackHandler(uc, nil)
	req := connect.NewRequest(&corev1.IngestReportRequest{Recipient: "dmarc+x@y"})
	ctx := rpc.WithPrincipal(t.Context(), model.Principal{OrgID: delivOrg, Scopes: model.AllScopes()})
	_, err := h.IngestReport(ctx, req)
	requireReason(t, err, reason.Unauthenticated)
	worker := rpc.WithServicePrincipal(t.Context(), rpc.ServicePrincipal{Name: rpc.WorkerService})
	_, err = h.IngestReport(worker, req)
	requireReason(t, err, reason.UnauthorizedScope)
	assert.Empty(t, uc.ingested)
}

func TestMountFeedbackIngestRequiresReportsAuth(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{
		Authenticator: identStubAuth{}, FeedbackIngest: rpc.NewFeedbackHandler(&fakeFeedback{}, nil),
	})
	require.Error(t, err)
}
