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
	s := newIdentStack(t)
	ctx := t.Context()

	created, err := s.webhooks.CreateWebhookEndpoint(ctx, identAuthed(s.adminA, &corev1.CreateWebhookEndpointRequest{
		Url: "https://hooks.acme.example/concord", Events: []string{"email.delivered", "domain.verified"}, IdempotencyKey: "w1",
	}))
	require.NoError(t, err)
	ep := created.Msg.GetEndpoint()
	assert.Regexp(t, `^whsec_`, created.Msg.GetSigningSecret())
	assert.Equal(t, []string{"email.delivered", "domain.verified"}, ep.GetEvents())
	assert.True(t, ep.GetActive())
	assert.NotNil(t, ep.GetCreateTime())
	assert.Nil(t, ep.GetFailingSinceTime())

	list, err := s.webhooks.ListWebhookEndpoints(ctx, identAuthed(s.adminA, &corev1.ListWebhookEndpointsRequest{Page: &corev1.PageRequest{PageSize: 10}}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetEndpoints(), 1)
	assert.Equal(t, ep.GetId(), list.Msg.GetEndpoints()[0].GetId())
	other, err := s.webhooks.ListWebhookEndpoints(ctx, identAuthed(s.adminB, &corev1.ListWebhookEndpointsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, other.Msg.GetEndpoints())

	// Queue one delivery directly, then list and replay it.
	clk := clock.NewManual(identEpoch)
	ids := idgen.New(clk)
	u, err := ids.NewUUID()
	require.NoError(t, err)
	require.NoError(t, webhook.NewFanout(ids, clk).Publish(ctx, s.store.Stores(), s.orgA, []model.OrgEvent{{
		ID: model.NewEventID(u), Type: model.WebhookDomainVerified, OccurredAt: identEpoch,
	}}))
	dels, err := s.webhooks.ListWebhookDeliveries(ctx, identAuthed(s.adminA, &corev1.ListWebhookDeliveriesRequest{EndpointId: ep.GetId()}))
	require.NoError(t, err)
	require.Len(t, dels.Msg.GetDeliveries(), 1)
	d := dels.Msg.GetDeliveries()[0]
	assert.Equal(t, corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING, d.GetStatus())
	assert.Equal(t, "domain.verified", d.GetEventType())
	assert.NotNil(t, d.GetNextRetryTime())

	rep, err := s.webhooks.ReplayWebhookDelivery(ctx, identAuthed(s.adminA, &corev1.ReplayWebhookDeliveryRequest{DeliveryId: d.GetId(), IdempotencyKey: "r1"}))
	require.NoError(t, err)
	assert.Equal(t, d.GetEventId(), rep.Msg.GetDelivery().GetEventId())
	assert.NotEqual(t, d.GetId(), rep.Msg.GetDelivery().GetId())

	// Errors map to stable reasons.
	_, err = s.webhooks.CreateWebhookEndpoint(ctx, identAuthed(s.adminA, &corev1.CreateWebhookEndpointRequest{
		Url: "https://127.0.0.1/", Events: []string{"email.sent"}, IdempotencyKey: "w2",
	}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = s.webhooks.ListWebhookEndpoints(ctx, identAuthed("", &corev1.ListWebhookEndpointsRequest{}))
	identRequireReason(t, err, reason.Unauthenticated)
	readOnly, _ := s.createKey(s.adminA, "webhook:read")
	_, err = s.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(readOnly, &corev1.DeleteWebhookEndpointRequest{EndpointId: ep.GetId()}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = s.webhooks.CreateWebhookEndpoint(ctx, identAuthed(readOnly, &corev1.CreateWebhookEndpointRequest{}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = s.webhooks.ReplayWebhookDelivery(ctx, identAuthed(readOnly, &corev1.ReplayWebhookDeliveryRequest{}))
	identRequireReason(t, err, reason.UnauthorizedScope)
	_, err = s.webhooks.ReplayWebhookDelivery(ctx, identAuthed(s.adminB, &corev1.ReplayWebhookDeliveryRequest{DeliveryId: d.GetId(), IdempotencyKey: "r2"}))
	identRequireReason(t, err, reason.NotFound)
	_, err = s.webhooks.ListWebhookDeliveries(ctx, identAuthed(s.adminA, &corev1.ListWebhookDeliveriesRequest{EndpointId: "bad"}))
	identRequireReason(t, err, reason.InvalidArgument)
	_, err = s.webhooks.ListWebhookDeliveries(ctx, identAuthed("", &corev1.ListWebhookDeliveriesRequest{}))
	identRequireReason(t, err, reason.Unauthenticated)
	_, err = s.webhooks.ListWebhookEndpoints(ctx, identAuthed(s.adminA, &corev1.ListWebhookEndpointsRequest{Page: &corev1.PageRequest{PageToken: "%%%"}}))
	identRequireReason(t, err, reason.InvalidArgument)

	_, err = s.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(s.adminA, &corev1.DeleteWebhookEndpointRequest{EndpointId: ep.GetId()}))
	require.NoError(t, err)
	_, err = s.webhooks.DeleteWebhookEndpoint(ctx, identAuthed(s.adminA, &corev1.DeleteWebhookEndpointRequest{EndpointId: ep.GetId()}))
	identRequireReason(t, err, reason.NotFound)
}
