package rpc

import (
	"context"
	"log/slog"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/webhook"
)

// WebhookUseCases is what the webhook handler needs (implemented by
// *webhook.Service).
type WebhookUseCases interface {
	// Create registers an endpoint.
	Create(ctx context.Context, p model.Principal, in webhook.CreateInput) (webhook.Created, error)
	// List lists endpoints.
	List(ctx context.Context, p model.Principal, page model.PageRequest) (model.Page[model.WebhookEndpoint], error)
	// Delete deletes an endpoint.
	Delete(ctx context.Context, p model.Principal, id, idempotencyKey string) error
	// ListDeliveries lists an endpoint's deliveries.
	ListDeliveries(ctx context.Context, p model.Principal, endpointID string, page model.PageRequest) (model.Page[model.WebhookDelivery], error)
	// Replay queues a delivery again.
	Replay(ctx context.Context, p model.Principal, deliveryID, idempotencyKey string) (model.WebhookDelivery, error)
}

// WebhookHandler implements corev1connect.WebhookServiceHandler.
type WebhookHandler struct {
	uc  WebhookUseCases
	log *slog.Logger
}

var _ corev1connect.WebhookServiceHandler = (*WebhookHandler)(nil)

// NewWebhookHandler returns the WebhookService handler (log may be nil).
func NewWebhookHandler(uc WebhookUseCases, log *slog.Logger) *WebhookHandler {
	return &WebhookHandler{uc: uc, log: orDiscard(log)}
}

// CreateWebhookEndpoint registers an endpoint; the signing secret is in the
// response once.
func (h *WebhookHandler) CreateWebhookEndpoint(ctx context.Context, req *connect.Request[corev1.CreateWebhookEndpointRequest]) (*connect.Response[corev1.CreateWebhookEndpointResponse], error) {
	const proc = corev1connect.WebhookServiceCreateWebhookEndpointProcedure
	p, err := RequirePrincipal(ctx, model.ScopeWebhookWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	m := req.Msg
	created, err := h.uc.Create(ctx, p, webhook.CreateInput{URL: m.GetUrl(), Events: m.GetEvents(), IdempotencyKey: m.GetIdempotencyKey()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateWebhookEndpointResponse{
		Endpoint:      webhookEndpoint(&created.Endpoint),
		SigningSecret: created.Secret,
	}), nil
}

// ListWebhookEndpoints lists endpoints without secrets.
func (h *WebhookHandler) ListWebhookEndpoints(ctx context.Context, req *connect.Request[corev1.ListWebhookEndpointsRequest]) (*connect.Response[corev1.ListWebhookEndpointsResponse], error) {
	const proc = corev1connect.WebhookServiceListWebhookEndpointsProcedure
	p, err := RequirePrincipal(ctx, model.ScopeWebhookRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.List(ctx, p, identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.WebhookEndpoint, len(page.Items))
	for i := range page.Items {
		out[i] = webhookEndpoint(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListWebhookEndpointsResponse{Endpoints: out, Page: identPageResponse(page.NextCursor)}), nil
}

// DeleteWebhookEndpoint deletes an endpoint and its deliveries.
func (h *WebhookHandler) DeleteWebhookEndpoint(ctx context.Context, req *connect.Request[corev1.DeleteWebhookEndpointRequest]) (*connect.Response[corev1.DeleteWebhookEndpointResponse], error) {
	const proc = corev1connect.WebhookServiceDeleteWebhookEndpointProcedure
	p, err := RequirePrincipal(ctx, model.ScopeWebhookWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if err := h.uc.Delete(ctx, p, req.Msg.GetEndpointId(), req.Msg.GetIdempotencyKey()); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.DeleteWebhookEndpointResponse{}), nil
}

// ListWebhookDeliveries lists an endpoint's deliveries, newest first.
func (h *WebhookHandler) ListWebhookDeliveries(ctx context.Context, req *connect.Request[corev1.ListWebhookDeliveriesRequest]) (*connect.Response[corev1.ListWebhookDeliveriesResponse], error) {
	const proc = corev1connect.WebhookServiceListWebhookDeliveriesProcedure
	p, err := RequirePrincipal(ctx, model.ScopeWebhookRead)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	page, err := h.uc.ListDeliveries(ctx, p, req.Msg.GetEndpointId(), identPageRequest(req.Msg.GetPage()))
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	out := make([]*corev1.WebhookDelivery, len(page.Items))
	for i := range page.Items {
		out[i] = webhookDelivery(&page.Items[i])
	}
	return connect.NewResponse(&corev1.ListWebhookDeliveriesResponse{Deliveries: out, Page: identPageResponse(page.NextCursor)}), nil
}

// ReplayWebhookDelivery queues a new delivery of the same event.
func (h *WebhookHandler) ReplayWebhookDelivery(ctx context.Context, req *connect.Request[corev1.ReplayWebhookDeliveryRequest]) (*connect.Response[corev1.ReplayWebhookDeliveryResponse], error) {
	const proc = corev1connect.WebhookServiceReplayWebhookDeliveryProcedure
	p, err := RequirePrincipal(ctx, model.ScopeWebhookWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	d, err := h.uc.Replay(ctx, p, req.Msg.GetDeliveryId(), req.Msg.GetIdempotencyKey())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.ReplayWebhookDeliveryResponse{Delivery: webhookDelivery(&d)}), nil
}

func webhookEndpoint(e *model.WebhookEndpoint) *corev1.WebhookEndpoint {
	events := make([]string, len(e.Events))
	for i, t := range e.Events {
		events[i] = string(t)
	}
	return &corev1.WebhookEndpoint{
		Id: string(e.ID), Url: e.URL, Events: events, Active: e.Active, DisabledReason: e.DisabledReason,
		CreateTime: identTimestamp(e.CreatedAt), FailingSinceTime: identTimestamp(e.FailingSince),
	}
}

func webhookStatus(s model.WebhookDeliveryStatus) corev1.WebhookDeliveryStatus {
	switch s {
	case model.WebhookPending:
		return corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_PENDING
	case model.WebhookDelivered:
		return corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DELIVERED
	case model.WebhookRetrying:
		return corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_RETRYING
	case model.WebhookDLQ:
		return corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_DLQ
	default:
		return corev1.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_UNSPECIFIED
	}
}

func webhookDelivery(d *model.WebhookDelivery) *corev1.WebhookDelivery {
	out := &corev1.WebhookDelivery{
		Id: string(d.ID), EndpointId: string(d.EndpointID), EventId: string(d.EventID), EventType: string(d.EventType),
		Status: webhookStatus(d.Status), Attempts: int32(min(d.Attempts, 1<<30)), //nolint:gosec // bounded above
		LastHttpCode: int32(min(max(d.LastHTTPCode, 0), 999)),
		CreateTime:   identTimestamp(d.CreatedAt),
	}
	if d.Status.Due() {
		out.NextRetryTime = identTimestamp(d.NextRetryAt)
	}
	return out
}
