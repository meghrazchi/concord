package billingaccount

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
)

// The credit ledger and the provider's customer balance (ADR-027 addendum
// 2026-12-24). The ledger is the source of truth. The provider takes the
// balance off an invoice before it charges, so the core does two things for
// each organization, in this order:
//
//  1. write a usage entry for every invoice that used credit (and give it
//     back for a voided one);
//  2. mirror every other ledger entry that the provider does not have yet.
//
// Afterwards the provider's credit equals the ledger balance. A difference
// is drift: it is measured and alerted on, never "fixed" by guessing.

// CreditSync is the outcome of syncing one organization.
type CreditSync struct {
	// Drift is the provider's credit minus the ledger balance after the sync.
	Drift int64
}

// creditBalances returns the driver's customer balance, when the driver has
// one and the ledger is wired.
func (s *Service) creditBalances() (billing.CreditBalances, bool) {
	balances, ok := s.deps.Provider.(billing.CreditBalances)
	return balances, ok && s.deps.Credits != nil
}

// SyncCredits brings the provider's customer balance of one organization and
// its ledger together. It is idempotent: a usage entry is keyed by its
// invoice and a mirrored entry by its ledger ID, so it may run at any time
// and in any replica.
func (s *Service) SyncCredits(ctx context.Context, customer model.BillingCustomer) (CreditSync, error) {
	balances, ok := s.creditBalances()
	if !ok {
		return CreditSync{}, nil
	}
	state, err := balances.CreditState(ctx, customer.Ref)
	if err != nil {
		return CreditSync{}, fmt.Errorf("billingaccount: read credit balance: %w", err)
	}
	if err := s.recordUsed(ctx, customer.OrgID, state.Changes); err != nil {
		return CreditSync{}, err
	}
	balance, entries, err := s.deps.Credits.LedgerState(ctx, customer.OrgID)
	if err != nil {
		return CreditSync{}, fmt.Errorf("billingaccount: read ledger: %w", err)
	}
	credit, err := s.mirrorEntries(ctx, balances, customer.Ref, state, entries)
	if err != nil {
		return CreditSync{}, err
	}
	return CreditSync{Drift: credit - balance.Amount}, nil
}

// recordUsed writes the ledger entries of the credit invoices used.
func (s *Service) recordUsed(ctx context.Context, orgID model.OrgID, changes []billing.BalanceChange) error {
	currency, err := s.deps.Credits.LedgerCurrency(ctx, orgID)
	if err != nil {
		return fmt.Errorf("billingaccount: ledger currency: %w", err)
	}
	provider := s.deps.Provider.Name()
	for _, change := range changes {
		if change.Currency != currency || change.InvoiceID == "" {
			continue // another currency stays visible as drift
		}
		switch {
		case change.Kind == billing.BalanceApplied && change.Amount < 0:
			_, err = s.deps.Credits.RecordUsage(ctx, credits.UsageInput{
				OrgID: orgID, Provider: provider, InvoiceID: change.InvoiceID, Amount: -change.Amount,
			})
		case change.Kind == billing.BalanceUnapplied && change.Amount > 0:
			_, err = s.deps.Credits.ReturnUsage(ctx, orgID, provider, change.InvoiceID)
		}
		if err != nil {
			return fmt.Errorf("billingaccount: record credit usage: %w", err)
		}
	}
	return nil
}

// mirrorEntries adjusts the provider's balance by the ledger entries it does
// not have, additions first, and returns the credit afterwards. A removal
// never takes the provider below zero, which would charge the customer.
func (s *Service) mirrorEntries(ctx context.Context, balances billing.CreditBalances, ref string,
	state billing.BalanceState, entries []model.CreditEntry,
) (int64, error) {
	mirrored := map[string]bool{}
	for _, change := range state.Changes {
		if change.EntryID != "" {
			mirrored[change.EntryID] = true
		}
	}
	credit := state.Credit
	for _, adding := range []bool{true, false} {
		pending := mirrorable(entries)
		for i := range pending {
			entry := &pending[i]
			if (entry.Amount > 0) != adding || mirrored[string(entry.ID)] {
				continue
			}
			amount := entry.Amount
			if !adding {
				amount = -min(-amount, max(0, credit))
			}
			if amount == 0 {
				continue
			}
			err := balances.AdjustCredit(ctx, billing.CreditAdjustment{
				CustomerRef: ref, EntryID: string(entry.ID), Amount: amount, Currency: entry.Currency,
			})
			if err != nil {
				return 0, fmt.Errorf("billingaccount: adjust credit balance: %w", err)
			}
			credit += amount
		}
	}
	return credit, nil
}

// mirrorable drops the entries that came from the provider's balance: usage
// and the return of usage.
func mirrorable(entries []model.CreditEntry) []model.CreditEntry {
	used := map[model.CreditEntryID]bool{}
	out := make([]model.CreditEntry, 0, len(entries))
	for i := range entries {
		switch {
		case entries[i].Kind == model.CreditUsage:
			used[entries[i].ID] = true
		case entries[i].Amount != 0 && !used[entries[i].Reverses]:
			out = append(out, entries[i])
		}
	}
	return out
}

// CreditReconciliation is what one reconciliation pass found.
type CreditReconciliation struct {
	// Checked is the organizations compared, Failed those that could not be.
	Checked, Failed int
	// Drifted is the organizations whose provider credit differs from the
	// ledger, and Drift the sum of the absolute differences.
	Drifted int
	Drift   int64
}

// ReconcileCredits syncs every organization with a credit ledger and a
// customer, and sets the drift gauges. A pass that cannot list or reach the
// provider leaves the gauges as they are.
func (s *Service) ReconcileCredits(ctx context.Context) (CreditReconciliation, error) {
	var result CreditReconciliation
	if _, ok := s.creditBalances(); !ok {
		return result, nil
	}
	after := model.OrgID("")
	consecutive := 0
	for {
		page, err := s.deps.Store.ListCreditBillingCustomers(ctx, s.deps.Provider.Name(), after, statePageSize)
		if err != nil {
			s.countCreditSync(ctx, "error")
			return result, fmt.Errorf("billingaccount: list credit customers: %w", err)
		}
		for _, customer := range page {
			synced, err := s.SyncCredits(ctx, customer)
			if err != nil {
				result.Failed++
				s.countCreditSync(ctx, "error")
				s.log.WarnContext(ctx, "credit reconciliation failed for an organization", "org_id", customer.OrgID, "error", err)
				consecutive++
				if consecutive >= maxConsecutiveFailures {
					return result, errProviderDown
				}
				continue
			}
			consecutive = 0
			result.Checked++
			s.countCreditSync(ctx, s.noteDrift(ctx, customer.OrgID, synced.Drift, &result))
		}
		if len(page) < statePageSize {
			break
		}
		after = page[len(page)-1].OrgID
	}
	s.creditDriftOrgs.Store(int64(result.Drifted))
	s.creditDrift.Store(result.Drift)
	if result.Failed > 0 {
		return result, errors.New("billingaccount: some organizations could not be reconciled")
	}
	s.lastCreditSync.Store(s.now().Unix())
	return result, nil
}

// noteDrift adds one organization's drift to result and names the outcome.
func (s *Service) noteDrift(ctx context.Context, orgID model.OrgID, drift int64, result *CreditReconciliation) string {
	if drift == 0 {
		return "ok"
	}
	result.Drifted++
	result.Drift += max(drift, -drift)
	s.log.WarnContext(ctx, "credit balance drift between the ledger and the billing provider", "org_id", orgID, "drift", drift)
	return "drift"
}

// syncCreditsAfter syncs one organization right after a webhook about its
// invoice or purchase. A failure never fails the webhook: the periodic
// reconciliation does the same work.
func (s *Service) syncCreditsAfter(ctx context.Context, event billing.Event) {
	switch event.Type {
	case billing.EventPaymentRecovered, billing.EventPaymentFailed, billing.EventPaymentPending,
		billing.EventCreditPurchased, billing.EventCreditPurchaseReversed:
	default:
		return
	}
	if _, ok := s.creditBalances(); !ok || event.CustomerRef == "" {
		return
	}
	orgID, err := s.deps.Store.FindBillingCustomerOrg(ctx, s.deps.Provider.Name(), event.CustomerRef)
	if err != nil {
		return // apply already reported an unknown customer
	}
	if _, err := s.SyncCredits(ctx, model.BillingCustomer{OrgID: orgID, Ref: event.CustomerRef}); err != nil {
		s.countCreditSync(ctx, "error")
		s.log.WarnContext(ctx, "credit sync after a billing event failed", "org_id", orgID, "error", err)
	}
}

func (s *Service) countCreditSync(ctx context.Context, result string) {
	s.creditSyncs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}

// registerReconcileMetrics registers the provisioning and credit
// reconciliation instruments.
func (s *Service) registerReconcileMetrics(meter metric.Meter) error {
	var err error
	if s.provisions, err = meter.Int64Counter("concord_billing_customer_provisioning_total",
		metric.WithDescription("Billing customers created for organizations, by result (ok, error)."), metric.WithUnit("{customer}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if s.creditSyncs, err = meter.Int64Counter("concord_billing_credit_sync_total",
		metric.WithDescription("Organizations whose credit ledger was compared with the provider's balance, by result (ok, drift, error)."),
		metric.WithUnit("{organization}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	return s.registerReconcileGauges(meter)
}

// registerReconcileGauges names every gauge literally: the alert rule checker
// finds metrics by the name in the instrument call.
func (s *Service) registerReconcileGauges(meter metric.Meter) error {
	errs := make([]error, 0, 4)
	_, err := meter.Int64ObservableGauge("concord_billing_customer_provisioning_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last provisioning pass that ended without an error; 0 before the first."),
		metric.WithUnit("s"), observeValue(&s.lastProvision))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_credit_sync_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last credit reconciliation that ended without an error; 0 before the first."),
		metric.WithUnit("s"), observeValue(&s.lastCreditSync))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_credit_drift_organizations",
		metric.WithDescription("Organizations whose credit at the provider differs from the ledger, at the last reconciliation."),
		metric.WithUnit("{organization}"), observeValue(&s.creditDriftOrgs))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_credit_drift_amount",
		metric.WithDescription("Sum of the absolute differences between provider credit and ledger balance, in the smallest currency unit."),
		metric.WithUnit("{cent}"), observeValue(&s.creditDrift))
	errs = append(errs, err)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	return nil
}
