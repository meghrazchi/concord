package rpc_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestWebhookRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()

	created, err := stack.webhooks.CreateWebhookEndpoint(ctx, identAuthed(stack.adminA, &corev1.CreateWebhookEndpointRequest{
		Url: "https://hooks.acme.example/concord", Events: []string{"email.delivered", "domain.verified"}, IdempotencyKey: "w1",
	}))
	require.NoError(t, err)
	endpoint := created.Msg.GetEndpoint()
	assert.Regexp(t, `^whsec_`, created.Msg.GetSigningSecret())
	assert.Equal(t, []string{"email.delivered", "domain.verified"}, endpoint.GetEvents())
	assert.True(t, endpoint.GetActive())
	assert.NotNil(t, endpoint.GetCreateTime())
	assert.Nil(t, endpoint.GetFailingSinceTime())

	list, err := stack.webhooks.ListWebhookEndpoints(ctx, identAuthed(stack.adminA, &corev1.ListWebhookEndpointsRequest{Page: &corev1.PageRequest{PageSize: 10}}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetEndpoints(), 1)
	assert.Equal(t, endpoint.GetId(), list.Msg.GetEndpoints()[0].GetId())
	other, err := stack.webhooks.ListWebhookEndpoints(ctx, identAuthed(stack.adminB, &corev1.ListWebhookEndpointsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, other.Msg.GetEndpoints())

	// Queue one delivery directly, then list and replay it.
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	u, err := ids.NewUUID()
	require.NoError(t, err)
	require.NoError(t, webhook.NewFanout(ids, clk).Publish(ctx, stack.store.Stores(), stack.orgA, []model.OrgEvent{{
		ID: model.NewEventID(u), Type: model.WebhookDomainVerified, OccurredAt: identEpoch,
	}}))
	dels, err := stack.webhooks.ListWebhookDeliveries(ctx, identAuthed(stack.adminA, &corev1.ListWebhookDeliveriesRequest{EndpointId: endpoint.GetId()}))
	require.NoError(t, err)
	require.Len(t, dels.Msg.GetDeliveries(), 1)
	delivery := dels.Msg.GetDeliveries()[0]
	assert.Equal(t, corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING, delivery.GetStatus())
	assert.Equal(t, "domain.verified", delivery.GetEventType())
	assert.NotNil(t, delivery.GetNextRetryTime())

	rep, err := stack.webhooks.ReplayWebhookDelivery(ctx, identAuthed(stack.adminA, &corev1.ReplayWebhookDeliveryRequest{DeliveryId: delivery.GetId(), IdempotencyKey: "r1"}))
	require.NoError(t, err)
	assert.Equal(t, delivery.GetEventId(), rep.Msg.GetDelivery().GetEventId())
	assert.NotEqual(t, delivery.GetId(), rep.Msg.GetDelivery().GetId())

	// Errors map to stable reasons.
	_, err = stack.webhooks.CreateWebhookEndpoint(ctx, identAuthed(stack.adminA, &corev1.CreateWebhookEndpointRequest{
		Url: "https://127.0.0.1/", Events: []string{"email.sent"}, IdempotencyKey: "w2",
	}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = stack.webhooks.ListWebhookEndpoints(ctx, identAuthed("", &corev1.ListWebhookEndpointsRequest{}))
	identRequireReason(t, err, reason.Unauthenticated)
	readOnly, _ := stack.createKey(stack.adminA, "webhook:read")
	_, err = stack.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(readOnly, &corev1.DeleteWebhookEndpointRequest{EndpointId: endpoint.GetId()}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = stack.webhooks.CreateWebhookEndpoint(ctx, identAuthed(readOnly, &corev1.CreateWebhookEndpointRequest{}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = stack.webhooks.ReplayWebhookDelivery(ctx, identAuthed(readOnly, &corev1.ReplayWebhookDeliveryRequest{}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = stack.webhooks.ReplayWebhookDelivery(ctx, identAuthed(stack.adminB, &corev1.ReplayWebhookDeliveryRequest{DeliveryId: delivery.GetId(), IdempotencyKey: "r2"}))
	identRequireReason(t, err, reason.NotFound)
	_, err = stack.webhooks.ListWebhookDeliveries(ctx, identAuthed(stack.adminA, &corev1.ListWebhookDeliveriesRequest{EndpointId: "bad"}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = stack.webhooks.ListWebhookDeliveries(ctx, identAuthed("", &corev1.ListWebhookDeliveriesRequest{}))
	identRequireReason(t, err, reason.Unauthenticated)
	_, err = stack.webhooks.ListWebhookEndpoints(ctx, identAuthed(stack.adminA, &corev1.ListWebhookEndpointsRequest{Page: &corev1.PageRequest{PageToken: "%%%"}}))
	identRequireReason(t, err, reason.InvalidArgument)

	_, err = stack.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(stack.adminA, &corev1.DeleteWebhookEndpointRequest{EndpointId: endpoint.GetId()}))
	require.NoError(t, err)
	_, err = stack.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(stack.adminA, &corev1.DeleteWebhookEndpointRequest{EndpointId: endpoint.GetId()}))
	identRequireReason(t, err, reason.NotFound)
}
