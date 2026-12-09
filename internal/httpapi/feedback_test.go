package httpapi_test

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var fbDay = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

func (f *fakeCore) GetDMARCSummary(_ context.Context, r *connect.Request[corev1.GetDMARCSummaryRequest]) (*connect.Response[corev1.GetDMARCSummaryResponse], error) {
	if err := f.record("GetDMARCSummary", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	c := &corev1.DMARCCounts{Messages: 10, DkimPass: 8, SpfPass: 9, DmarcPass: 9, DmarcFail: 1, DispositionNone: 10}
	return connect.NewResponse(&corev1.GetDMARCSummaryResponse{
		DomainName: "acme.com", Total: c, Reports: 2, Reporters: []string{"google.com"},
		Days: []*corev1.DMARCDay{{Day: timestamppb.New(fbDay), Total: c, Sources: []*corev1.DMARCSource{
			{SourceIp: "192.0.2.10", Counts: c, PlatformIp: true},
		}}},
	}), nil
}

func (f *fakeCore) GetTLSReportSummary(_ context.Context, r *connect.Request[corev1.GetTLSReportSummaryRequest]) (*connect.Response[corev1.GetTLSReportSummaryResponse], error) {
	if err := f.record("GetTLSReportSummary", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.GetTLSReportSummaryResponse{
		DomainName: "acme.com", SuccessfulSessions: 100, FailedSessions: 3, Reports: 1,
		Days: []*corev1.TLSReportDay{{Day: timestamppb.New(fbDay), SuccessfulSessions: 100, FailedSessions: 3, Results: []*corev1.TLSResultCount{
			{PolicyType: "sts", ResultType: "certificate-expired", Sessions: 3},
		}}},
	}), nil
}

func TestGetDMARCSummary(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/dmarc?days=7"})
	require.Equal(t, 200, w.Code, w.Body.String())
	got, ok := f.last().msg.(*corev1.GetDMARCSummaryRequest)
	require.True(t, ok)
	assert.Equal(t, "dom_1", got.GetDomainId())
	assert.Equal(t, int32(7), got.GetDays())
	m := decode(t, w)
	assert.Equal(t, "dom_1", m["domain_id"])
	assert.Equal(t, "acme.com", m["domain_name"])
	assert.InDelta(t, 7, m["days"], 0)
	assert.Equal(t, []any{"google.com"}, m["reporters"])
	total, ok := m["total"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 1, total["dmarc_fail"], 0)
	data, ok := m["data"].([]any)
	require.True(t, ok)
	require.Len(t, data, 1)
	day, ok := data[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "2026-12-06", day["date"])
	sources, ok := day["sources"].([]any)
	require.True(t, ok)
	src, ok := sources[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "192.0.2.10", src["source_ip"])
	assert.Equal(t, true, src["platform_ip"])
	assert.InDelta(t, 10, src["messages"], 0)
}

func TestGetTLSReportSummary(t *testing.T) {
	t.Parallel()
	api, f := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/tls-reports"})
	require.Equal(t, 200, w.Code, w.Body.String())
	got, ok := f.last().msg.(*corev1.GetTLSReportSummaryRequest)
	require.True(t, ok)
	assert.Equal(t, int32(30), got.GetDays(), "the default period")
	m := decode(t, w)
	assert.InDelta(t, 3, m["failed_sessions"], 0)
	assert.Equal(t, []any{}, m["reporters"], "an empty list, never null")
	data, ok := m["data"].([]any)
	require.True(t, ok)
	day, ok := data[0].(map[string]any)
	require.True(t, ok)
	results, ok := day["results"].([]any)
	require.True(t, ok)
	r, ok := results[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "certificate-expired", r["result_type"])
}

func TestFeedbackSummaryErrors(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, path := range []string{"/v1/domains/dom_1/dmarc", "/v1/domains/dom_1/tls-reports"} {
		for _, days := range []string{"0", "401", "x", "1.5"} {
			w := do(t, api, reqSpec{method: "GET", path: path + "?days=" + days})
			assert.Equal(t, 400, w.Code, days)
			assert.Equal(t, "INVALID_ARGUMENT", decode(t, w)["reason"])
		}
	}
	assert.Zero(t, core.callCount(), "invalid input never reaches the core")
	core.setFail(reason.Errorf(reason.UnauthorizedScope, "missing analytics:read"))
	w := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/dmarc"})
	assert.Equal(t, 403, w.Code)
	core.setFail(reason.Errorf(reason.NotFound, "no such domain"))
	w = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_2/tls-reports"})
	assert.Equal(t, 404, w.Code)
}
