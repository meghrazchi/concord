package rpc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestWebhookStatus(t *testing.T) {
	t.Parallel()
	for in, want := range map[model.WebhookDeliveryStatus]corev1.WebhookDeliveryStatus{
		model.WebhookPending:   corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING,
		model.WebhookDelivered: corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DELIVERED,
		model.WebhookRetrying:  corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_RETRYING,
		model.WebhookDLQ:       corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DLQ,
		"other":                corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_UNSPECIFIED,
	} {
		assert.Equal(t, want, webhookStatus(in), in)
	}
}

func TestWebhookDeliveryConversion(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	d := webhookDelivery(&model.WebhookDelivery{
		ID: "whd_1", EndpointID: "whk_1", EventID: "evt_1", EventType: model.WebhookEmailSent, Status: model.WebhookDelivered,
		Attempts: 3, LastHTTPCode: 204, NextRetryAt: at, CreatedAt: at,
	})
	assert.Equal(t, int32(3), d.GetAttempts())
	assert.Equal(t, int32(204), d.GetLastHttpCode())
	assert.Nil(t, d.GetNextRetryTime(), "a finished delivery has no next attempt")
	assert.Equal(t, at, d.GetCreateTime().AsTime())
	e := webhookEndpoint(&model.WebhookEndpoint{ID: "whk_1", FailingSince: at, DisabledReason: "x"})
	assert.Equal(t, at, e.GetFailingSinceTime().AsTime())
	assert.Equal(t, "x", e.GetDisabledReason())
}
