package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var svcToken = strings.Repeat("s", 32)

type fakeResults struct {
	got []deliveryresult.Result
	err error
}

func (f *fakeResults) Record(_ context.Context, rs []deliveryresult.Result) (deliveryresult.Summary, error) {
	f.got = rs
	return deliveryresult.Summary{Recorded: len(rs), Rejected: 1, Ignored: 2}, f.err
}

// tenantAuth accepts any key as a tenant principal.
type tenantAuth struct{}

func (tenantAuth) Authenticate(context.Context, string) (model.Principal, error) {
	return model.Principal{OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", Scopes: model.AllScopes()}, nil
}

func deliveryClient(t *testing.T, uc rpc.DeliveryResultUseCases) corev1connect.DeliveryEventServiceClient {
	t.Helper()
	auth, err := rpc.NewServiceToken(rpc.WorkerService, svcToken)
	require.NoError(t, err)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: tenantAuth{}, ServiceAuthenticator: auth,
		DeliveryEvents: rpc.NewDeliveryEventHandler(uc, nil),
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewDeliveryEventServiceClient(srv.Client(), srv.URL)
}

func withToken[T any](msg *T, token string) *connect.Request[T] {
	req := connect.NewRequest(msg)
	if token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestRecordDeliveryResults(t *testing.T) {
	t.Parallel()
	results := &fakeResults{}
	c := deliveryClient(t, results)
	occurredAt := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	resp, err := c.RecordDeliveryResults(t.Context(), withToken(&corev1.RecordDeliveryResultsRequest{Results: []*corev1.DeliveryResult{
		{
			EventKey: "k", Kind: corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_BOUNCE, ReturnPath: "b@x",
			Recipient: "r@x", SmtpCode: 550, EnhancedStatus: "5.1.1", Diagnostic: "d", FeedbackType: "f",
			OccurTime: timestamppb.New(occurredAt),
		},
		{EventKey: "k2", Kind: corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_UNSPECIFIED, SmtpCode: 100000},
	}}, svcToken))
	require.NoError(t, err)
	assert.Equal(t, uint32(2), resp.Msg.GetRecorded())
	assert.Equal(t, uint32(1), resp.Msg.GetRejected())
	assert.Equal(t, uint32(2), resp.Msg.GetIgnored())
	require.Len(t, results.got, 2)
	assert.Equal(t, deliveryresult.Result{
		EventKey: "k", Kind: deliveryresult.KindBounce, ReturnPath: "b@x", Recipient: "r@x", SMTPCode: 550,
		Enhanced: "5.1.1", Diagnostic: "d", FeedbackType: "f", OccurredAt: occurredAt,
	}, results.got[0])
	assert.Equal(t, deliveryresult.Kind(""), results.got[1].Kind)
	assert.Equal(t, 0, results.got[1].SMTPCode, "an out-of-range code is dropped")
	assert.True(t, results.got[1].OccurredAt.IsZero())
}

func TestRecordDeliveryResultsAuthentication(t *testing.T) {
	t.Parallel()
	uc := &fakeResults{}
	c := deliveryClient(t, uc)
	for name, token := range map[string]string{
		"none": "", "wrong": strings.Repeat("x", 32), "tenant key": "concord_live_abc", "prefix": svcToken[:31],
	} {
		_, err := c.RecordDeliveryResults(t.Context(), withToken(&corev1.RecordDeliveryResultsRequest{}, token))
		require.Error(t, err, name)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), name)
	}
	assert.Nil(t, uc.got, "the use case is never reached")
}

func TestRecordDeliveryResultsErrors(t *testing.T) {
	t.Parallel()
	uc := &fakeResults{err: model.ErrUnavailable}
	c := deliveryClient(t, uc)
	_, err := c.RecordDeliveryResults(t.Context(), withToken(&corev1.RecordDeliveryResultsRequest{}, svcToken))
	r, _, _ := reason.FromError(err)
	assert.Equal(t, reason.Unavailable, r)

	big := make([]*corev1.DeliveryResult, deliveryresult.MaxBatch+1)
	for i := range big {
		big[i] = &corev1.DeliveryResult{}
	}
	_, err = c.RecordDeliveryResults(t.Context(), withToken(&corev1.RecordDeliveryResultsRequest{Results: big}, svcToken))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDeliveryEventsNeedServiceAuth(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{
		Authenticator: tenantAuth{}, DeliveryEvents: rpc.NewDeliveryEventHandler(&fakeResults{}, nil),
	})
	require.Error(t, err)

	// A tenant principal is not a service principal.
	ctx := rpc.WithPrincipal(t.Context(), model.Principal{OrgID: "org_x"})
	_, err = rpc.RequireServicePrincipal(ctx)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = rpc.NewDeliveryEventHandler(&fakeResults{}, nil).RecordDeliveryResults(ctx, connect.NewRequest(&corev1.RecordDeliveryResultsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestServiceToken(t *testing.T) {
	t.Parallel()
	_, err := rpc.NewServiceToken("w", "short")
	require.ErrorIs(t, err, model.ErrInvalid)
	a, err := rpc.NewServiceToken("w", svcToken)
	require.NoError(t, err)
	p, err := a.AuthenticateService(t.Context(), svcToken)
	require.NoError(t, err)
	assert.Equal(t, "w", p.Name)
	for _, bad := range []string{"", svcToken + "x", strings.ToUpper(svcToken)} {
		_, err = a.AuthenticateService(t.Context(), bad)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
}
