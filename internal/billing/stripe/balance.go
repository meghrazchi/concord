package stripe

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/meghrazchi/concord/internal/billing"
)

// EntryMetadataKey is the balance transaction metadata key that names the
// Concord ledger entry the transaction mirrors.
const EntryMetadataKey = "concord_credit_entry"

// maxBalancePages bounds the pages of balance transactions read for one
// customer (100 each); a longer history is an error, never a silent cut.
const maxBalancePages = 100

var _ billing.CreditBalances = (*Provider)(nil)

type balanceTransaction struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Amount   int64             `json:"amount"`
	Currency string            `json:"currency"`
	Invoice  string            `json:"invoice"`
	Metadata map[string]string `json:"metadata"`
}

// Stripe's customer balance is what the customer owes: a negative balance is
// credit. billing.BalanceState counts credit as positive, so every amount
// changes sign here and in AdjustCredit.
func toBalanceChange(tx balanceTransaction) billing.BalanceChange {
	kind := billing.BalanceOther
	switch tx.Type {
	case "adjustment":
		kind = billing.BalanceAdjustment
	case "applied_to_invoice":
		kind = billing.BalanceApplied
	case "unapplied_from_invoice":
		kind = billing.BalanceUnapplied
	}
	return billing.BalanceChange{
		ID: tx.ID, Kind: kind, Amount: -tx.Amount, Currency: tx.Currency, InvoiceID: tx.Invoice,
		EntryID: tx.Metadata[EntryMetadataKey],
	}
}

// CreditState implements billing.CreditBalances: the customer's balance
// transactions, oldest first. The credit is their sum, so the two always
// agree even when an invoice finalizes during the read.
func (p *Provider) CreditState(ctx context.Context, customerRef string) (billing.BalanceState, error) {
	if customerRef == "" {
		return billing.BalanceState{}, errors.New("stripe: a customer reference is required")
	}
	path := "/v1/customers/" + url.PathEscape(customerRef) + "/balance_transactions"
	var state billing.BalanceState
	after := ""
	for range maxBalancePages {
		query := url.Values{}
		query.Set("limit", "100")
		if after != "" {
			query.Set("starting_after", after)
		}
		var page struct {
			Data    []balanceTransaction `json:"data"`
			HasMore bool                 `json:"has_more"`
		}
		if err := p.call(ctx, http.MethodGet, path, query, "", &page); err != nil {
			return billing.BalanceState{}, err
		}
		for _, tx := range page.Data {
			change := toBalanceChange(tx)
			state.Credit += change.Amount
			state.Changes = append(state.Changes, change)
		}
		if !page.HasMore || len(page.Data) == 0 {
			slices.Reverse(state.Changes) // Stripe lists the newest first
			return state, nil
		}
		after = page.Data[len(page.Data)-1].ID
	}
	return billing.BalanceState{}, fmt.Errorf("stripe: more than %d pages of balance transactions", maxBalancePages)
}

// AdjustCredit implements billing.CreditBalances. The ledger entry is the
// Idempotency-Key and the metadata of the transaction: Stripe forgets a key
// after a day, so the core also looks for the metadata before it adjusts.
func (p *Provider) AdjustCredit(ctx context.Context, adjustment billing.CreditAdjustment) error {
	if err := adjustment.Validate(); err != nil {
		return err //nolint:wrapcheck // already names the field
	}
	form := url.Values{}
	form.Set("amount", strconv.FormatInt(-adjustment.Amount, 10))
	form.Set("currency", adjustment.Currency)
	form.Set("description", "Concord credits")
	form.Set("metadata["+EntryMetadataKey+"]", adjustment.EntryID)
	path := "/v1/customers/" + url.PathEscape(adjustment.CustomerRef) + "/balance_transactions"
	return p.call(ctx, http.MethodPost, path, form, "concord-credit-"+adjustment.EntryID, nil)
}
