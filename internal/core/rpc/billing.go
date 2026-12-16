package rpc

import (
	"context"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/model"
)

// stripeSignatureHeader is the header the billing provider signs its
// webhooks in; the edge forwards its value in HandleBillingWebhookRequest.
const stripeSignatureHeader = "Stripe-Signature"

// BillingUseCases is what the billing handler needs (implemented by
// *billingaccount.Service).
type BillingUseCases interface {
	// CreateCheckout returns the provider's hosted checkout URL for the
	// principal's organization.
	CreateCheckout(ctx context.Context, p model.Principal, in billingaccount.CheckoutInput) (string, error)
	// CreatePortal returns the provider's hosted customer portal URL for the
	// principal's organization.
	CreatePortal(ctx context.Context, p model.Principal) (string, error)
	// CreateCreditCheckout returns the provider's hosted one-time payment
	// URL for buying credits.
	CreateCreditCheckout(ctx context.Context, p model.Principal, amount int64) (string, error)
}

var _ BillingUseCases = (*billingaccount.Service)(nil)

// BillingWebhookUseCases is what the edge handler needs for the billing
// provider's webhook (implemented by *billingaccount.Service).
type BillingWebhookUseCases interface {
	// HandleWebhook verifies and applies one webhook request.
	HandleWebhook(ctx context.Context, header http.Header, body []byte) (billingaccount.WebhookResult, error)
}

var _ BillingWebhookUseCases = (*billingaccount.Service)(nil)

// StaffBillingUseCases is what the payment method sync of AdminService needs
// (implemented by *billingaccount.Service).
type StaffBillingUseCases interface {
	// SyncPaymentMethods applies the catalog's payment methods to the
	// provider and reports the drift.
	SyncPaymentMethods(ctx context.Context, dryRun bool) (billingaccount.SyncResult, error)
	// SyncPrices makes the provider's products and prices match the
	// catalog's and reports the drift.
	SyncPrices(ctx context.Context, dryRun bool) ([]billing.Drift, error)
}

var _ StaffBillingUseCases = (*billingaccount.Service)(nil)

// BillingHandler implements corev1connect.BillingServiceHandler.
type BillingHandler struct {
	uc  BillingUseCases
	log *slog.Logger
}

var _ corev1connect.BillingServiceHandler = (*BillingHandler)(nil)

// NewBillingHandler returns the BillingService handler (log may be nil).
func NewBillingHandler(uc BillingUseCases, log *slog.Logger) *BillingHandler {
	return &BillingHandler{uc: uc, log: orDiscard(log)}
}

// CreateCheckoutSession returns the URL of the hosted checkout (billing:write).
func (h *BillingHandler) CreateCheckoutSession(ctx context.Context, req *connect.Request[corev1.CreateCheckoutSessionRequest]) (*connect.Response[corev1.CreateCheckoutSessionResponse], error) {
	const proc = corev1connect.BillingServiceCreateCheckoutSessionProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeBillingWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	url, err := h.uc.CreateCheckout(ctx, principal, billingaccount.CheckoutInput{Plan: req.Msg.GetPlan(), Interval: req.Msg.GetInterval()})
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateCheckoutSessionResponse{Url: url}), nil
}

// CreatePortalSession returns the URL of the hosted customer portal
// (billing:write).
func (h *BillingHandler) CreatePortalSession(ctx context.Context, _ *connect.Request[corev1.CreatePortalSessionRequest]) (*connect.Response[corev1.CreatePortalSessionResponse], error) {
	const proc = corev1connect.BillingServiceCreatePortalSessionProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeBillingWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	url, err := h.uc.CreatePortal(ctx, principal)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreatePortalSessionResponse{Url: url}), nil
}

// CreateCreditCheckoutSession returns the URL of the hosted page where the
// organization buys credits (billing:write).
func (h *BillingHandler) CreateCreditCheckoutSession(ctx context.Context, req *connect.Request[corev1.CreateCreditCheckoutSessionRequest]) (*connect.Response[corev1.CreateCreditCheckoutSessionResponse], error) {
	const proc = corev1connect.BillingServiceCreateCreditCheckoutSessionProcedure
	principal, err := RequirePrincipal(ctx, model.ScopeBillingWrite)
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	url, err := h.uc.CreateCreditCheckout(ctx, principal, req.Msg.GetAmount())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.CreateCreditCheckoutSessionResponse{Url: url}), nil
}

// WithBillingWebhook turns on HandleBillingWebhook; without it (the
// deployment has no hosted billing) it answers NOT_FOUND. It returns h.
func (h *EdgeHandler) WithBillingWebhook(uc BillingWebhookUseCases) *EdgeHandler {
	h.billing = uc
	return h
}

// HandleBillingWebhook hands the provider's webhook to the core.
func (h *EdgeHandler) HandleBillingWebhook(ctx context.Context, req *connect.Request[corev1.HandleBillingWebhookRequest]) (*connect.Response[corev1.HandleBillingWebhookResponse], error) {
	const proc = corev1connect.EdgeServiceHandleBillingWebhookProcedure
	if err := requireEdge(ctx); err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	if h.billing == nil {
		return nil, identFail(ctx, h.log, proc, model.ErrNotFound)
	}
	header := http.Header{stripeSignatureHeader: {req.Msg.GetSignature()}}
	result, err := h.billing.HandleWebhook(ctx, header, req.Msg.GetBody())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	return connect.NewResponse(&corev1.HandleBillingWebhookResponse{EventType: result.EventType, Outcome: result.Outcome}), nil
}

// WithBilling turns on SyncBillingPaymentMethods; without it the call
// answers NOT_FOUND. It returns h.
func (h *AdminHandler) WithBilling(uc StaffBillingUseCases) *AdminHandler {
	h.billing = uc
	return h
}

// SyncBillingPaymentMethods applies the catalog's payment methods to the
// billing provider and reports the drift.
func (h *AdminHandler) SyncBillingPaymentMethods(ctx context.Context, req *connect.Request[corev1.SyncBillingPaymentMethodsRequest]) (*connect.Response[corev1.SyncBillingPaymentMethodsResponse], error) {
	const proc = corev1connect.AdminServiceSyncBillingPaymentMethodsProcedure
	svc, err := RequireServicePrincipal(ctx)
	if err == nil && svc.Name != AdminService {
		err = model.ErrPermissionDenied
	}
	if err == nil && h.billing == nil {
		err = model.ErrNotFound
	}
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	result, err := h.billing.SyncPaymentMethods(ctx, req.Msg.GetDryRun())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	priceDrift, err := h.billing.SyncPrices(ctx, req.Msg.GetDryRun())
	if err != nil {
		return nil, identFail(ctx, h.log, proc, err)
	}
	h.log.InfoContext(ctx, "billing payment methods and prices synced", "staff_id", req.Msg.GetStaffId(), "dry_run", req.Msg.GetDryRun(),
		"drift", len(result.Drift), "price_drift", len(priceDrift))
	return connect.NewResponse(&corev1.SyncBillingPaymentMethodsResponse{
		Applied: result.Applied, Drift: billingDriftMessages(result.Drift), PriceDrift: billingDriftMessages(priceDrift),
	}), nil
}

func billingDriftMessages(drifts []billing.Drift) []*corev1.BillingDrift {
	out := make([]*corev1.BillingDrift, 0, len(drifts))
	for _, drift := range drifts {
		out = append(out, &corev1.BillingDrift{Plan: drift.Plan, Kind: drift.Kind, Detail: drift.Detail})
	}
	return out
}
