package credits

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Audit actions of the credit the billing provider used and gave back.
const (
	ActionUsage         = "credit.usage"
	ActionUsageReturned = "credit.usage_returned"
)

// OutcomeNothingToUse means the ledger had no credit left for the usage.
const OutcomeNothingToUse = "nothing_to_use"

// usageReturnReason is the fixed reason of the reversal of a usage entry.
const usageReturnReason = "Invoice voided, credit given back"

// UsageInput is credit the billing provider took off an invoice before it
// charged the payment method. One credit is one smallest unit of the
// currency, so the plan prices of plans.yaml are what credits pay for.
type UsageInput struct {
	// OrgID is the organization.
	OrgID model.OrgID
	// Provider names the billing driver.
	Provider string
	// InvoiceID is the provider's invoice: one invoice uses credit once.
	InvoiceID string
	// Amount is the credit used, positive.
	Amount int64
}

func usageKey(provider, invoiceID string) string { return "usage:" + provider + ":" + invoiceID }

// RecordUsage writes the usage entry of an invoice. It never takes more than
// the balance: what the provider used beyond it stays visible as drift
// between the ledger and the provider. Idempotent on the invoice.
func (s *Service) RecordUsage(ctx context.Context, in UsageInput) (string, error) {
	if in.Provider == "" || in.InvoiceID == "" || in.Amount <= 0 {
		return "", model.Invalid("usage", "needs a provider, an invoice and a positive amount")
	}
	key := usageKey(in.Provider, in.InvoiceID)
	switch _, err := s.deps.Credits.GetCreditEntryByKey(ctx, in.OrgID, key); {
	case err == nil:
		return OutcomeDuplicate, nil
	case !errors.Is(err, model.ErrNotFound):
		return "", fmt.Errorf("credits: find usage: %w", err)
	}
	balance, err := s.deps.Credits.CreditBalance(ctx, in.OrgID)
	if err != nil {
		return "", fmt.Errorf("credits: usage: %w", err)
	}
	amount := min(in.Amount, balance.Amount)
	if amount <= 0 {
		return OutcomeNothingToUse, nil
	}
	id, err := s.newEntryID()
	if err != nil {
		return "", err
	}
	entry := model.CreditEntry{
		ID: id, Kind: model.CreditUsage, Amount: -amount, Currency: balance.Currency,
		ActorType: model.CreditActorSystem, Actor: "system", IdempotencyKey: key, CreatedAt: s.now(),
	}
	var created bool
	err = s.deps.Tx.InTenantTx(ctx, in.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var appendErr error
		if _, created, appendErr = tx.Credits.AppendCreditEntry(ctx, in.OrgID, entry); appendErr != nil || !created {
			return appendErr //nolint:wrapcheck // wrapped below
		}
		return s.recordBillingAudit(ctx, tx, in.OrgID, ActionUsage)
	})
	switch {
	case errors.Is(err, model.ErrIdempotencyConflict):
		return OutcomeDuplicate, nil // another replica recorded it with another balance
	case err != nil:
		return "", fmt.Errorf("credits: usage: %w", err)
	case !created:
		return OutcomeDuplicate, nil
	}
	return OutcomeRecorded, nil
}

// ReturnUsage reverses the usage entry of an invoice whose credit the
// provider gave back (a voided invoice). An invoice that used no credit is
// OutcomeUnknownPurchase. Idempotent on the invoice.
func (s *Service) ReturnUsage(ctx context.Context, orgID model.OrgID, provider, invoiceID string) (string, error) {
	used, err := s.deps.Credits.GetCreditEntryByKey(ctx, orgID, usageKey(provider, invoiceID))
	if errors.Is(err, model.ErrNotFound) {
		return OutcomeUnknownPurchase, nil
	}
	if err != nil {
		return "", fmt.Errorf("credits: find usage: %w", err)
	}
	id, err := s.newEntryID()
	if err != nil {
		return "", err
	}
	reversal := model.CreditEntry{
		ID: id, Kind: model.CreditReversal, Reverses: used.ID, Amount: -used.Amount,
		ActorType: model.CreditActorSystem, Actor: "system", Reason: usageReturnReason,
		IdempotencyKey: "usage-reversal:" + provider + ":" + invoiceID, CreatedAt: s.now(),
	}
	var created bool
	err = s.deps.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		var reverseErr error
		if _, created, reverseErr = tx.Credits.ReverseCreditEntry(ctx, orgID, reversal); reverseErr != nil || !created {
			return reverseErr //nolint:wrapcheck // wrapped below
		}
		return s.recordBillingAudit(ctx, tx, orgID, ActionUsageReturned)
	})
	var rejection *model.RejectionError
	switch {
	case errors.As(err, &rejection):
		return OutcomeAlreadyReversed, nil
	case err != nil:
		return "", fmt.Errorf("credits: return usage: %w", err)
	case !created:
		return OutcomeDuplicate, nil
	}
	return OutcomeRecorded, nil
}

// LedgerState returns the balance of an organization and all its entries,
// oldest first, for the reconciliation with the billing provider.
func (s *Service) LedgerState(ctx context.Context, orgID model.OrgID) (model.CreditBalance, []model.CreditEntry, error) {
	var entries []model.CreditEntry
	page := model.PageRequest{Size: model.MaxCreditPage}
	for {
		found, err := s.deps.Credits.ListCreditEntries(ctx, orgID, page)
		if err != nil {
			return model.CreditBalance{}, nil, fmt.Errorf("credits: ledger: %w", err)
		}
		entries = append(entries, found.Items...)
		if found.NextCursor == "" {
			break
		}
		page.Cursor = found.NextCursor
	}
	slices.Reverse(entries)
	balance, err := s.deps.Credits.CreditBalance(ctx, orgID)
	if err != nil {
		return model.CreditBalance{}, nil, fmt.Errorf("credits: ledger balance: %w", err)
	}
	return balance, entries, nil
}
