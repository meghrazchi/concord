package credits

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Outcomes of a purchase or a reversal from the billing provider, the label
// of the purchases metric.
const (
	OutcomeRecorded         = "recorded"
	OutcomeDuplicate        = "duplicate"
	OutcomeCurrencyMismatch = "currency_mismatch"
	OutcomeUnknownPurchase  = "unknown_purchase"
	OutcomeAlreadyReversed  = "already_reversed"
)

// reversalReason is the fixed reason of the reversal of a refunded or
// disputed purchase: no free text from the provider reaches the ledger.
const reversalReason = "Payment refunded or disputed"

// PurchaseInput is a confirmed payment for credits.
type PurchaseInput struct {
	// OrgID is the organization that paid.
	OrgID model.OrgID
	// Provider names the billing driver ("stripe").
	Provider string
	// PaymentID is the provider's ID of the payment (a Stripe payment
	// intent): one payment credits once, however often its event arrives.
	PaymentID string
	// Amount is the amount paid, in the smallest unit of Currency; it
	// becomes the credit one for one.
	Amount int64
	// Currency is the payment's lower-case ISO 4217 currency.
	Currency string
}

// RecordPurchase writes the purchase entry of a payment the provider
// confirmed (payment_intent.succeeded), never one that is pending. It is
// idempotent on the payment: a repeat adds nothing and reports
// OutcomeDuplicate. A payment in another currency than the organization's
// ledger is not credited and reports OutcomeCurrencyMismatch (staff
// resolve it with the payment in hand). Errors: ErrInvalid for a malformed
// input, a wrapped store failure otherwise.
func (s *Service) RecordPurchase(ctx context.Context, in PurchaseInput) (string, error) {
	if in.PaymentID == "" || in.Provider == "" {
		return "", model.Invalid("payment_id", "is required")
	}
	id, err := s.newEntryID()
	if err != nil {
		return "", err
	}
	entry := model.CreditEntry{
		ID: id, Kind: model.CreditPurchase, Amount: in.Amount, Currency: in.Currency, ActorType: model.CreditActorStripe, Actor: in.Provider,
		IdempotencyKey: model.CreditPurchaseKey(in.Provider, in.PaymentID), CreatedAt: s.now(),
	}
	if err := entry.Validate(); err != nil {
		return "", fmt.Errorf("credits: purchase: %w", err)
	}
	var created bool
	err = s.deps.Tx.InTenantTx(ctx, in.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var appendErr error
		if _, created, appendErr = tx.Credits.AppendCreditEntry(ctx, in.OrgID, entry); appendErr != nil || !created {
			return appendErr //nolint:wrapcheck // wrapped below
		}
		return s.recordBillingAudit(ctx, tx, in.OrgID, ActionPurchase)
	})
	outcome := OutcomeRecorded
	switch {
	case errors.Is(err, model.ErrInvalid) && s.ledgerCurrencyDiffers(ctx, in):
		outcome = OutcomeCurrencyMismatch
	case err != nil:
		return "", fmt.Errorf("credits: purchase: %w", err)
	case !created:
		outcome = OutcomeDuplicate
	}
	s.purchases.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	return outcome, nil
}

// ledgerCurrencyDiffers reports a ledger that already counts in another
// currency than the payment.
func (s *Service) ledgerCurrencyDiffers(ctx context.Context, in PurchaseInput) bool {
	balance, err := s.deps.Credits.CreditBalance(ctx, in.OrgID)
	return err == nil && balance.Entries > 0 && balance.Currency != in.Currency
}

// ReversePurchase appends the reversal of the purchase a refunded or
// disputed payment made. A payment that credited nothing (it was not a
// credit purchase, or is still pending) reports OutcomeUnknownPurchase and
// changes nothing; one that was reversed already (by staff, by the refund
// or by the dispute) reports OutcomeAlreadyReversed. Idempotent on the
// payment.
func (s *Service) ReversePurchase(ctx context.Context, orgID model.OrgID, provider, paymentID string) (string, error) {
	if paymentID == "" || provider == "" {
		return "", model.Invalid("payment_id", "is required")
	}
	purchase, err := s.deps.Credits.GetCreditEntryByKey(ctx, orgID, model.CreditPurchaseKey(provider, paymentID))
	if errors.Is(err, model.ErrNotFound) {
		return OutcomeUnknownPurchase, nil
	}
	if err != nil {
		return "", fmt.Errorf("credits: find purchase: %w", err)
	}
	id, err := s.newEntryID()
	if err != nil {
		return "", err
	}
	reversal := model.CreditEntry{
		ID: id, Kind: model.CreditReversal, Reverses: purchase.ID, Amount: -1, ActorType: model.CreditActorStripe, Actor: provider,
		Reason: reversalReason, IdempotencyKey: model.CreditPurchaseReversalKey(provider, paymentID), CreatedAt: s.now(),
	}
	var created bool
	err = s.deps.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		var reverseErr error
		if _, created, reverseErr = tx.Credits.ReverseCreditEntry(ctx, orgID, reversal); reverseErr != nil || !created {
			return reverseErr //nolint:wrapcheck // wrapped below
		}
		return s.recordBillingAudit(ctx, tx, orgID, ActionPurchaseReversed)
	})
	var rejection *model.RejectionError
	switch {
	case errors.As(err, &rejection):
		s.purchases.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", OutcomeAlreadyReversed)))
		return OutcomeAlreadyReversed, nil
	case err != nil:
		return "", fmt.Errorf("credits: reverse purchase: %w", err)
	case !created:
		return OutcomeDuplicate, nil
	}
	s.reversals.Add(ctx, 1, metric.WithAttributes(attribute.String("source", "provider")))
	return OutcomeRecorded, nil
}

// recordBillingAudit writes the organization's audit row of an entry the
// core wrote on the provider's word.
func (s *Service) recordBillingAudit(ctx context.Context, tx ports.Stores, orgID model.OrgID, action string) error {
	if _, err := s.deps.Audit.RecordService(ctx, tx.Audit, orgID, ServiceName, audit.Entry{Action: action, ResultReason: audit.ResultOK}); err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}
