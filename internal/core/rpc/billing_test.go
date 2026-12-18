package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

func TestBillingService_needsTheBillingScope(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	ctx := t.Context()

	opened, err := stack.billing.CreateCheckoutSession(ctx, identAuthed(stack.orgs[0].key, &corev1.CreateCheckoutSessionRequest{Plan: "starter"}))
	require.NoError(t, err)
	assert.Contains(t, opened.Msg.GetUrl(), "checkout.memory.invalid")
	portal, err := stack.billing.CreatePortalSession(ctx, identAuthed(stack.orgs[0].key, &corev1.CreatePortalSessionRequest{}))
	require.NoError(t, err)
	assert.Contains(t, portal.Msg.GetUrl(), "portal.memory.invalid")

	sendOnly, _ := stack.createKey(stack.orgs[0].key, "send:tx")
	_, err = stack.billing.CreateCheckoutSession(ctx, identAuthed(sendOnly, &corev1.CreateCheckoutSessionRequest{Plan: "starter"}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = stack.billing.CreatePortalSession(ctx, identAuthed(sendOnly, &corev1.CreatePortalSessionRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = stack.billing.CreatePortalSession(ctx, identAuthed("", &corev1.CreatePortalSessionRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestBillingService_refusalsKeepTheirReasons(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	ctx := t.Context()

	_, err := stack.billing.CreateCheckoutSession(ctx, identAuthed(stack.orgs[0].key, &corev1.CreateCheckoutSessionRequest{Plan: "free"}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = stack.billing.CreateCheckoutSession(ctx, identAuthed(stack.orgs[0].key, &corev1.CreateCheckoutSessionRequest{Plan: "platinum"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.billing.CreateCheckoutSession(ctx, identAuthed(stack.orgs[0].key, &corev1.CreateCheckoutSessionRequest{Plan: "starter", Interval: "daily"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// fakeBillingWebhook records what the edge handler passes on.
type fakeBillingWebhook struct {
	header http.Header
	body   []byte
	result billingaccount.WebhookResult
	err    error
}

func (f *fakeBillingWebhook) HandleWebhook(_ context.Context, header http.Header, body []byte) (billingaccount.WebhookResult, error) {
	f.header, f.body = header, body
	return f.result, f.err
}

func billingEdgeClient(t *testing.T, uc rpc.BillingWebhookUseCases) corev1connect.EdgeServiceClient {
	t.Helper()
	edgeAuth, err := rpc.NewServiceToken(rpc.EdgeService, edgeToken)
	require.NoError(t, err)
	handler := rpc.NewEdgeHandler(nil, nil, nil, nil)
	if uc != nil {
		handler.WithBillingWebhook(uc)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, EdgeAuthenticator: edgeAuth, Edge: handler}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewEdgeServiceClient(srv.Client(), srv.URL)
}

func TestEdgeService_handlesTheBillingWebhook(t *testing.T) {
	t.Parallel()
	body := []byte("{\"id\":\"evt_1\"}\n  ")
	fake := &fakeBillingWebhook{result: billingaccount.WebhookResult{EventType: billing.EventPaymentFailed, Outcome: billingaccount.OutcomeApplied}}
	client := billingEdgeClient(t, fake)

	got, err := client.HandleBillingWebhook(t.Context(), withToken(&corev1.HandleBillingWebhookRequest{Body: body, Signature: "t=1,v1=ab"}, edgeToken))

	require.NoError(t, err)
	assert.Equal(t, body, fake.body, "the body reaches the core byte for byte")
	assert.Equal(t, "t=1,v1=ab", fake.header.Get("Stripe-Signature"))
	assert.Equal(t, billing.EventPaymentFailed, got.Msg.GetEventType())
	assert.Equal(t, billingaccount.OutcomeApplied, got.Msg.GetOutcome())

	_, err = client.HandleBillingWebhook(t.Context(), withToken(&corev1.HandleBillingWebhookRequest{Body: body}, svcToken))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "another service's token is refused")
}

func TestEdgeService_billingWebhookFailures(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		uc   rpc.BillingWebhookUseCases
		want connect.Code
	}{
		"a signature that does not verify": {&fakeBillingWebhook{err: model.Invalid("signature", "no")}, connect.CodeInvalidArgument},
		"a driver without webhooks":        {&fakeBillingWebhook{err: model.ErrNotFound}, connect.CodeNotFound},
		"a store that is down":             {&fakeBillingWebhook{err: model.ErrUnavailable}, connect.CodeUnavailable},
		"billing not configured":           {nil, connect.CodeNotFound},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := billingEdgeClient(t, tc.uc)

			_, err := client.HandleBillingWebhook(t.Context(), withToken(&corev1.HandleBillingWebhookRequest{Body: []byte("{}")}, edgeToken))

			assert.Equal(t, tc.want, connect.CodeOf(err))
		})
	}
}

// fakeStaffBilling records the sync the admin handler asks for.
type fakeStaffBilling struct {
	dryRun bool
	result billingaccount.SyncResult
	prices []billing.Drift
	err    error
}

func (f *fakeStaffBilling) SyncPrices(_ context.Context, dryRun bool) ([]billing.Drift, error) {
	f.dryRun = dryRun
	return f.prices, f.err
}

func (f *fakeStaffBilling) SyncPaymentMethods(_ context.Context, dryRun bool) (billingaccount.SyncResult, error) {
	f.dryRun = dryRun
	return f.result, f.err
}

func billingAdminClient(t *testing.T, uc rpc.StaffBillingUseCases) corev1connect.AdminServiceClient {
	t.Helper()
	adminAuth, err := rpc.NewServiceToken(rpc.AdminService, adminToken)
	require.NoError(t, err)
	handler := rpc.NewAdminHandler(nil, nil)
	if uc != nil {
		handler.WithBilling(uc)
	}
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{Authenticator: tenantAuth{}, AdminAuthenticator: adminAuth, Admin: handler}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return corev1connect.NewAdminServiceClient(srv.Client(), srv.URL)
}

func TestAdminService_syncsBillingPaymentMethods(t *testing.T) {
	t.Parallel()
	fake := &fakeStaffBilling{result: billingaccount.SyncResult{
		Applied: false, Drift: []billing.Drift{{Plan: "growth", Kind: billing.DriftChanged, Detail: "want [card], have [card sepa_debit]"}},
	}, prices: []billing.Drift{{Plan: "starter", Kind: billing.DriftMissing, Detail: "price concord_starter_monthly_v1"}}}
	admin := billingAdminClient(t, fake)

	got, err := admin.SyncBillingPaymentMethods(t.Context(), withToken(&corev1.SyncBillingPaymentMethodsRequest{StaffId: "staff_ada", DryRun: true}, adminToken))

	require.NoError(t, err)
	assert.True(t, fake.dryRun)
	assert.False(t, got.Msg.GetApplied())
	require.Len(t, got.Msg.GetDrift(), 1)
	assert.Equal(t, "growth", got.Msg.GetDrift()[0].GetPlan())
	assert.Equal(t, billing.DriftChanged, got.Msg.GetDrift()[0].GetKind())
	require.Len(t, got.Msg.GetPriceDrift(), 1)
	assert.Equal(t, "starter", got.Msg.GetPriceDrift()[0].GetPlan())
	assert.Equal(t, billing.DriftMissing, got.Msg.GetPriceDrift()[0].GetKind())

	_, err = admin.SyncBillingPaymentMethods(t.Context(), withToken(&corev1.SyncBillingPaymentMethodsRequest{StaffId: "staff_ada"}, "wrong"))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	failing := billingAdminClient(t, &fakeStaffBilling{err: model.ErrUnavailable})
	_, err = failing.SyncBillingPaymentMethods(t.Context(), withToken(&corev1.SyncBillingPaymentMethodsRequest{StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	unwired := billingAdminClient(t, nil)
	_, err = unwired.SyncBillingPaymentMethods(t.Context(), withToken(&corev1.SyncBillingPaymentMethodsRequest{StaffId: "staff_ada"}, adminToken))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}
