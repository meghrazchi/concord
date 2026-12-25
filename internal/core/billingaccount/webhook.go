package billingaccount

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// WebhookResult is what the core did with a verified webhook request.
type WebhookResult struct {
	// EventType is the provider-neutral type (billing.Event*).
	EventType string
	// Outcome is one of the Outcome* constants.
	Outcome string
}

// HandleWebhook verifies a provider webhook (the driver checks the
// signature and its tolerance), skips an event ID it already handled, finds
// the organization of the event's customer and applies the event. The event
// ID is remembered only after the change succeeded, so a failure is
// retried by the provider. Errors: ErrInvalid for a request that does not
// verify, ErrNotFound when the driver has no webhooks, and a wrapped
// failure (the edge answers 503, the provider retries) when the stores fail.
func (s *Service) HandleWebhook(ctx context.Context, header http.Header, body []byte) (WebhookResult, error) {
	event, err := s.deps.Provider.HandleWebhook(ctx, header, body)
	switch {
	case errors.Is(err, billing.ErrUnsupported):
		return WebhookResult{}, fmt.Errorf("billingaccount: the %s driver has no webhooks: %w", s.deps.Provider.Name(), model.ErrNotFound)
	case errors.Is(err, billing.ErrInvalidSignature):
		s.signature.Add(ctx, 1)
		return WebhookResult{}, model.Invalid("signature", "the webhook signature does not verify")
	case err != nil:
		return WebhookResult{}, fmt.Errorf("billingaccount: webhook: %w", err)
	}
	provider := s.deps.Provider.Name()
	seen, err := s.deps.Store.HasBillingEvent(ctx, provider, event.ID)
	if err != nil {
		return WebhookResult{}, fmt.Errorf("billingaccount: check event: %w", err)
	}
	if seen {
		return s.count(ctx, event.Type, OutcomeDuplicate), nil
	}
	outcome, err := s.apply(ctx, event)
	if err != nil {
		s.count(ctx, event.Type, "error")
		return WebhookResult{}, fmt.Errorf("billingaccount: apply %s: %w", event.Type, err)
	}
	if _, err := s.deps.Store.RecordBillingEvent(ctx, provider, event.ID, s.deps.Clock.Now()); err != nil {
		s.count(ctx, event.Type, "error")
		return WebhookResult{}, fmt.Errorf("billingaccount: record event: %w", err)
	}
	s.syncCreditsAfter(ctx, event)
	return s.count(ctx, event.Type, outcome), nil
}

func (s *Service) count(ctx context.Context, eventType, outcome string) WebhookResult {
	s.events.Add(ctx, 1, metric.WithAttributes(attribute.String("type", eventType), attribute.String("outcome", outcome)))
	return WebhookResult{EventType: eventType, Outcome: outcome}
}

// apply performs the change an event asks for and names what it did.
func (s *Service) apply(ctx context.Context, event billing.Event) (string, error) {
	if event.Type == billing.EventIgnored {
		return OutcomeIgnored, nil
	}
	if event.CustomerRef == "" {
		return OutcomeNoCustomer, nil
	}
	orgID, err := s.deps.Store.FindBillingCustomerOrg(ctx, s.deps.Provider.Name(), event.CustomerRef)
	if errors.Is(err, model.ErrNotFound) {
		return OutcomeUnknownCustomer, nil
	}
	if err != nil {
		return "", fmt.Errorf("find customer: %w", err)
	}
	switch event.Type {
	case billing.EventPaymentFailed:
		return s.onPaymentFailed(ctx, orgID, event)
	case billing.EventPaymentRecovered:
		return s.onPaymentRecovered(ctx, orgID)
	case billing.EventPaymentPending:
		return OutcomePending, nil
	case billing.EventPlanChanged:
		return s.onPlanChanged(ctx, orgID, event)
	case billing.EventPlanEnded:
		return s.onPlanEnded(ctx, orgID)
	case billing.EventCreditPurchased:
		return s.onCreditPurchased(ctx, orgID, event)
	case billing.EventCreditPurchaseReversed:
		return s.onCreditPurchaseReversed(ctx, orgID, event)
	}
	return OutcomeIgnored, nil
}

// onPaymentFailed starts the grace period. A failure that arrives while one
// is running changes nothing (the period counts from the first failure), and
// the invoice of an organization with net terms counts from its due date.
func (s *Service) onPaymentFailed(ctx context.Context, orgID model.OrgID, event billing.Event) (string, error) {
	failedAt := s.deps.Clock.Now()
	if event.DueAt.After(failedAt) {
		failedAt = event.DueAt
	}
	started := false
	err := s.deps.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		org, err := tx.Organizations.GetOrganization(ctx, orgID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped by the caller
		}
		current, err := tx.Billing.GetBillingPaymentState(ctx, orgID)
		switch {
		case err == nil && !s.isStale(current, org):
			return nil
		case err != nil && !errors.Is(err, model.ErrNotFound):
			return err //nolint:wrapcheck // wrapped by the caller
		}
		previous := org.Plan
		if previous == s.deps.Plans.RestrictedName() {
			previous = ""
		}
		if err := tx.Billing.PutBillingPaymentState(ctx, orgID, model.BillingPaymentState{
			Status: model.PaymentStateGrace, FailedAt: failedAt, PreviousPlan: previous,
		}); err != nil {
			return err //nolint:wrapcheck // wrapped by the caller
		}
		started = true
		return s.recordAudit(ctx, tx, orgID, ActionPaymentFailed)
	})
	if err != nil {
		return "", fmt.Errorf("start grace: %w", err)
	}
	if !started {
		return OutcomeUnchanged, nil
	}
	s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", "grace_started")))
	return OutcomeApplied, nil
}

// isStale reports a restricted state whose plan was already given back (a
// crash between the two writes of a recovery): it no longer holds the
// organization back, so a new failure starts a new grace period.
func (s *Service) isStale(state model.BillingPaymentState, org model.Organization) bool {
	return state.Status == model.PaymentStateRestricted && org.Plan != s.deps.Plans.RestrictedName()
}

// onPaymentRecovered ends a failure: it gives the previous plan back to an
// organization the core restricted (unless staff changed the plan since)
// and forgets the state.
func (s *Service) onPaymentRecovered(ctx context.Context, orgID model.OrgID) (string, error) {
	state, err := s.deps.Store.GetBillingPaymentState(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return OutcomeUnchanged, nil
	}
	if err != nil {
		return "", fmt.Errorf("read payment state: %w", err)
	}
	if state.Status == model.PaymentStateRestricted {
		if err := s.restorePlan(ctx, orgID, state); err != nil {
			return "", err
		}
	}
	err = s.deps.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Billing.DeleteBillingPaymentState(ctx, orgID); err != nil {
			return err //nolint:wrapcheck // wrapped by the caller
		}
		return s.recordAudit(ctx, tx, orgID, ActionPaymentRecovered)
	})
	if err != nil {
		return "", fmt.Errorf("recover payment: %w", err)
	}
	s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", "recovered")))
	return OutcomeApplied, nil
}

// restorePlan gives back the plan an organization had before the core
// restricted it. A plan staff set meanwhile stays; a plan the catalog no
// longer knows becomes the default plan.
func (s *Service) restorePlan(ctx context.Context, orgID model.OrgID, state model.BillingPaymentState) error {
	org, err := s.deps.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		return fmt.Errorf("read organization: %w", err)
	}
	if org.Plan != s.deps.Plans.RestrictedName() {
		return nil
	}
	target := state.PreviousPlan
	if _, lookupErr := s.deps.Plans.Lookup(target); target == "" || target == s.deps.Plans.RestrictedName() || lookupErr != nil {
		target = s.deps.Plans.DefaultName()
	}
	if _, err := s.deps.PlanSetter.SetPlan(ctx, orgID, ServiceName, target, "billing-payment-recovered"); err != nil {
		return fmt.Errorf("restore plan: %w", err)
	}
	s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", "plan_restored")))
	return nil
}

// onPlanChanged assigns the plan the provider's price names. While the core
// holds the organization back for non-payment the change is remembered as
// the plan to restore, so a customer who upgrades and pays gets the new plan
// and one who has not paid does not.
func (s *Service) onPlanChanged(ctx context.Context, orgID model.OrgID, event billing.Event) (string, error) {
	if event.Plan == "" {
		return OutcomeUnknownPrice, nil
	}
	if _, err := s.deps.Plans.Lookup(event.Plan); err != nil || event.Plan == s.deps.Plans.RestrictedName() {
		return OutcomeUnknownPrice, nil //nolint:nilerr // a price that names no plan of the catalog is not an error of the event
	}
	return s.setOrRemember(ctx, orgID, event.Plan)
}

// onPlanEnded gives the organization the default plan: the subscription is
// over. A failure that was running is over with it.
func (s *Service) onPlanEnded(ctx context.Context, orgID model.OrgID) (string, error) {
	return s.setOrRemember(ctx, orgID, s.deps.Plans.DefaultName())
}

// setOrRemember sets the organization's plan to target, or, while it is
// restricted for non-payment, records target as the plan to restore. A plan
// change during grace updates the plan to restore as well.
func (s *Service) setOrRemember(ctx context.Context, orgID model.OrgID, target string) (string, error) {
	state, err := s.deps.Store.GetBillingPaymentState(ctx, orgID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return "", fmt.Errorf("read payment state: %w", err)
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		return "", fmt.Errorf("read organization: %w", err)
	}
	hasState := state.Status != ""
	if hasState && state.Status == model.PaymentStateRestricted && !s.isStale(state, org) {
		state.PreviousPlan = target
		if err := s.deps.Store.PutBillingPaymentState(ctx, orgID, state); err != nil {
			return "", fmt.Errorf("remember plan: %w", err)
		}
		return OutcomeApplied, nil
	}
	changed := false
	if org.Plan != target {
		if _, err := s.deps.PlanSetter.SetPlan(ctx, orgID, ServiceName, target, "billing-plan-change"); err != nil {
			return "", fmt.Errorf("set plan: %w", err)
		}
		changed = true
	}
	if hasState && state.Status == model.PaymentStateGrace {
		state.PreviousPlan = target
		if err := s.deps.Store.PutBillingPaymentState(ctx, orgID, state); err != nil {
			return "", fmt.Errorf("remember plan: %w", err)
		}
		changed = true
	}
	if !changed {
		return OutcomeUnchanged, nil
	}
	return OutcomeApplied, nil
}

// recordAudit writes the change in the organization's own log, in the
// transaction that makes it.
func (s *Service) recordAudit(ctx context.Context, tx ports.Stores, orgID model.OrgID, action string) error {
	_, err := s.deps.Audit.RecordService(ctx, tx.Audit, orgID, ServiceName, audit.Entry{Action: action, ResultReason: audit.ResultOK})
	if err != nil {
		return fmt.Errorf("audit %s: %w", action, err)
	}
	return nil
}

// now is the time of the injected clock.
func (s *Service) now() time.Time { return s.deps.Clock.Now() }

// onCreditPurchased adds the credits of a payment that succeeded. A payment
// the ledger cannot take (another currency) is logged and counted, never
// retried: a retry would fail the same way.
func (s *Service) onCreditPurchased(ctx context.Context, orgID model.OrgID, event billing.Event) (string, error) {
	if s.deps.Credits == nil {
		return OutcomeIgnored, nil
	}
	outcome, err := s.deps.Credits.RecordPurchase(ctx, credits.PurchaseInput{
		OrgID: orgID, Provider: s.deps.Provider.Name(), PaymentID: event.PaymentID, Amount: event.Amount, Currency: event.Currency,
	})
	if err != nil {
		return "", fmt.Errorf("record credit purchase: %w", err)
	}
	return s.creditOutcome(ctx, orgID, outcome), nil
}

// onCreditPurchaseReversed takes back the credits of a refunded or disputed
// purchase.
func (s *Service) onCreditPurchaseReversed(ctx context.Context, orgID model.OrgID, event billing.Event) (string, error) {
	if s.deps.Credits == nil {
		return OutcomeIgnored, nil
	}
	outcome, err := s.deps.Credits.ReversePurchase(ctx, orgID, s.deps.Provider.Name(), event.PaymentID)
	if err != nil {
		return "", fmt.Errorf("reverse credit purchase: %w", err)
	}
	return s.creditOutcome(ctx, orgID, outcome), nil
}

// creditOutcome names what the ledger did, for the events metric.
func (s *Service) creditOutcome(ctx context.Context, orgID model.OrgID, outcome string) string {
	switch outcome {
	case credits.OutcomeRecorded:
		return OutcomeApplied
	case credits.OutcomeDuplicate, credits.OutcomeAlreadyReversed:
		return OutcomeUnchanged
	case credits.OutcomeCurrencyMismatch:
		s.log.ErrorContext(ctx, "a credit payment could not be credited: the currency differs from the ledger's", "org_id", orgID)
		return OutcomeCreditRejected
	}
	return OutcomeIgnored
}
