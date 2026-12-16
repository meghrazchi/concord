package httpapi

import (
	"net/http"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// maxPlanNameLen bounds the plan of a checkout request; plan names are short
// catalog keys.
const maxPlanNameLen = 64

type checkoutRequest struct {
	Plan     string `json:"plan"`
	Interval string `json:"interval"`
}

type billingSessionJSON struct {
	URL string `json:"url"`
}

// createCheckout serves POST /v1/billing/checkout (billing:write): the URL
// of the billing provider's hosted checkout for the organization to
// subscribe to a plan or change it. Concord never sees the payment details.
func (a *API) createCheckout(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in checkoutRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Plan == "" || len(in.Plan) > maxPlanNameLen || !printableASCII(in.Plan) {
		invalid(w, r, "plan", "plan must be the name of a plan, for example growth.")
		return
	}
	if in.Interval != "" && in.Interval != "monthly" && in.Interval != "yearly" {
		invalid(w, r, "interval", "interval must be monthly or yearly.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateCheckoutSessionRequest{Plan: in.Plan, Interval: in.Interval}, a.billing.CreateCheckoutSession)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, billingSessionJSON{URL: res.GetUrl()})
}

// createPortal serves POST /v1/billing/portal (billing:write): the URL of
// the billing provider's hosted customer portal.
func (a *API) createPortal(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	res, ok := call(a, w, r, &corev1.CreatePortalSessionRequest{}, a.billing.CreatePortalSession)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, billingSessionJSON{URL: res.GetUrl()})
}
