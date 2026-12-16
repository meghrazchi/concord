package concord

import (
	"context"
	"errors"
)

// Billing intervals of a checkout.
const (
	// IntervalMonthly bills every month; it is the default.
	IntervalMonthly = "monthly"
	// IntervalYearly bills every year.
	IntervalYearly = "yearly"
)

// CheckoutRequest names the plan to buy.
type CheckoutRequest struct {
	// Plan is the plan name from the catalog, for example "growth".
	Plan string `json:"plan"`
	// Interval is IntervalMonthly (the default when empty) or IntervalYearly.
	Interval string `json:"interval,omitempty"`
}

// BillingSession is a page hosted by the billing provider.
type BillingSession struct {
	// URL is the page. It is single-use and short-lived: open it at once and
	// never store it.
	URL string `json:"url"`
}

// CreateCheckout returns the billing provider's hosted checkout for the
// organization to subscribe to a plan or change it (POST
// /v1/billing/checkout). Concord never sees the payment details, and the
// plan changes only when the provider reports the result. It needs
// billing:write. Errors: ErrBillingNotEnabled when the deployment has no
// hosted billing, ErrPlanNotPurchasable for a plan with no price for the
// interval, ErrBillingByInvoice when the organization pays by invoice only,
// ErrUnavailable when the provider fails.
func (c *Client) CreateCheckout(ctx context.Context, req *CheckoutRequest) (*BillingSession, error) {
	if req == nil || req.Plan == "" {
		return nil, errors.New("concord: a checkout needs a plan")
	}
	var out BillingSession
	if err := c.do(ctx, "POST", "/v1/billing/checkout", nil, req, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreatePortal returns the billing provider's hosted customer portal, where
// the organization manages its saved payment methods and reads its invoices
// (POST /v1/billing/portal). It needs billing:write. Errors:
// ErrBillingNotEnabled, ErrUnavailable.
func (c *Client) CreatePortal(ctx context.Context) (*BillingSession, error) {
	var out BillingSession
	if err := c.do(ctx, "POST", "/v1/billing/portal", nil, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}
