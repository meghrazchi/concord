package httpapi

import (
	"net/http"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type creditsJSON struct {
	Balance          int64   `json:"balance"`
	Currency         string  `json:"currency"`
	NextExpiryAt     *string `json:"next_expiry_at"`
	NextExpiryAmount int64   `json:"next_expiry_amount"`
}

type creditEntryJSON struct {
	ID           string  `json:"id"`
	Kind         string  `json:"kind"`
	Amount       int64   `json:"amount"`
	BalanceAfter int64   `json:"balance_after"`
	Currency     string  `json:"currency"`
	ActorType    string  `json:"actor_type"`
	Reason       string  `json:"reason"`
	Reverses     *string `json:"reverses"`
	ExpiresAt    *string `json:"expires_at"`
	CreatedAt    *string `json:"created_at"`
}

func toCreditEntry(entry *corev1.CreditEntry) creditEntryJSON {
	return creditEntryJSON{
		ID: entry.GetId(), Kind: entry.GetKind(), Amount: entry.GetAmount(), BalanceAfter: entry.GetBalanceAfter(),
		Currency: entry.GetCurrency(), ActorType: entry.GetActorType(), Reason: entry.GetReason(),
		Reverses: nonEmpty(entry.GetReverses()), ExpiresAt: rfc3339(entry.GetExpireTime()), CreatedAt: rfc3339(entry.GetCreateTime()),
	}
}

// getCredits serves GET /v1/credits (credits:read): the balance and the
// soonest expiry of unused gift credit. An organization reads credits and
// never writes them.
func (a *API) getCredits(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	res, ok := call(a, w, r, &corev1.GetCreditsRequest{}, a.credits.GetCredits)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, creditsJSON{
		Balance: res.GetBalance(), Currency: res.GetCurrency(),
		NextExpiryAt: rfc3339(res.GetNextExpiryTime()), NextExpiryAmount: res.GetNextExpiryAmount(),
	})
}

// listCreditLedger serves GET /v1/credits/ledger (credits:read): the
// append-only history, newest first.
func (a *API) listCreditLedger(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListCreditLedgerRequest{PageSize: limit, PageToken: cursor}, a.credits.ListCreditLedger)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetEntries(), toCreditEntry), res.GetNextPageToken()))
}

type creditCheckoutRequest struct {
	Amount int64 `json:"amount"`
}

// createCreditCheckout serves POST /v1/billing/credits/checkout
// (billing:write): the URL of the billing provider's hosted payment page for
// buying credits. The credits are added only when the provider confirms the
// payment, never when the page opens.
func (a *API) createCreditCheckout(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in creditCheckoutRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Amount <= 0 {
		invalid(w, r, "amount", "amount must be a positive integer in the smallest unit of the currency.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateCreditCheckoutSessionRequest{Amount: in.Amount}, a.billing.CreateCreditCheckoutSession)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, billingSessionJSON{URL: res.GetUrl()})
}
