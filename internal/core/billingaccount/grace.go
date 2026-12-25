package billingaccount

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// GraceResult is what one grace check did.
type GraceResult struct {
	// InGrace is the organizations still in their grace period after the pass.
	InGrace int
	// Restricted is the organizations the pass moved to the restricted plan.
	Restricted int
	// Failed is the organizations the pass could not decide or change; the
	// next pass tries again.
	Failed int
}

// CheckGrace moves every organization whose grace period has ended to the
// restricted plan. It decides on the organization's own effective
// billing.payment_grace_days, so a change of the setting applies to
// failures already running. An organization it cannot decide stays as it is
// and is retried next pass: a failing store never restricts anyone.
func (s *Service) CheckGrace(ctx context.Context) (GraceResult, error) {
	var result GraceResult
	after := model.OrgID("")
	for {
		page, err := s.deps.Store.ListBillingPaymentStates(ctx, model.PaymentStateGrace, after, statePageSize)
		if err != nil {
			s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
			return result, fmt.Errorf("billingaccount: list payment states: %w", err)
		}
		for i := range page {
			switch expired, err := s.graceExpired(ctx, page[i]); {
			case err != nil:
				result.Failed++
				s.log.WarnContext(ctx, "billing grace check failed for an organization", "error", err)
			case !expired:
				result.InGrace++
			default:
				if err := s.restrict(ctx, page[i]); err != nil {
					result.Failed++
					s.log.WarnContext(ctx, "billing restriction failed for an organization", "error", err)
					continue
				}
				result.Restricted++
			}
		}
		if len(page) < statePageSize {
			break
		}
		after = page[len(page)-1].OrgID
	}
	restricted, err := s.countRestricted(ctx)
	if err != nil {
		s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return result, err
	}
	s.inGrace.Store(int64(result.InGrace))
	s.restricted.Store(int64(restricted))
	if result.Failed > 0 {
		s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "error")))
		return result, fmt.Errorf("billingaccount: %d organizations could not be checked", result.Failed)
	}
	s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("result", "ok")))
	s.lastGraceCheck.Store(s.now().Unix())
	return result, nil
}

// graceExpired reports whether the state's grace period has ended.
func (s *Service) graceExpired(ctx context.Context, state model.BillingPaymentState) (bool, error) {
	org, err := s.deps.Orgs.GetOrganization(ctx, state.OrgID)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil // deleted since the list; its rows go with it
	}
	if err != nil {
		return false, fmt.Errorf("read organization: %w", err)
	}
	effective, err := s.deps.Settings.Effective(ctx, org, settings.KeyPaymentGraceDays)
	if err != nil {
		return false, fmt.Errorf("read grace days: %w", err)
	}
	days, err := effective.Int(settings.MinPaymentGraceDays, settings.MaxPaymentGraceDays)
	if err != nil {
		return false, fmt.Errorf("read grace days: %w", err)
	}
	return !s.now().Before(state.GraceEnds(days)), nil
}

// restrict assigns the restricted plan and records that it did. The plan
// change comes first: a crash between the two leaves the state in grace with
// the plan already restricted, and the next pass finishes the job, which is
// harmless because assigning the plan again changes nothing.
func (s *Service) restrict(ctx context.Context, state model.BillingPaymentState) error {
	if _, err := s.deps.PlanSetter.SetPlan(ctx, state.OrgID, ServiceName, s.deps.Plans.RestrictedName(), "billing-grace-expired"); err != nil {
		return fmt.Errorf("set restricted plan: %w", err)
	}
	restricted := state
	restricted.Status, restricted.RestrictedAt = model.PaymentStateRestricted, s.now()
	err := s.deps.Tx.InTenantTx(ctx, state.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Billing.PutBillingPaymentState(ctx, state.OrgID, restricted); err != nil {
			return err //nolint:wrapcheck // wrapped below
		}
		return s.recordAudit(ctx, tx, state.OrgID, ActionRestricted)
	})
	if err != nil {
		return fmt.Errorf("record restriction: %w", err)
	}
	s.transitions.Add(ctx, 1, metric.WithAttributes(attribute.String("kind", "restricted")))
	return nil
}

func (s *Service) countRestricted(ctx context.Context) (int, error) {
	total := 0
	after := model.OrgID("")
	for {
		page, err := s.deps.Store.ListBillingPaymentStates(ctx, model.PaymentStateRestricted, after, statePageSize)
		if err != nil {
			return 0, fmt.Errorf("billingaccount: list restricted states: %w", err)
		}
		total += len(page)
		if len(page) < statePageSize {
			return total, nil
		}
		after = page[len(page)-1].OrgID
	}
}

// Run checks the grace periods every Interval, forgets old webhook event
// IDs, and compares the payment method configuration with the catalog every
// DriftInterval, until ctx ends. A failed pass is logged and counted, never
// fatal: the next one retries.
func (s *Service) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var lastDrift time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if _, err := s.CheckGrace(ctx); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "billing grace check failed", "error", err)
		}
		if _, err := s.deps.Store.PruneBillingEvents(ctx, s.now().Add(-s.cfg.EventRetention)); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "pruning billing webhook events failed", "error", err)
		}
		s.reconcile(ctx)
		if lastDrift.IsZero() || s.now().Sub(lastDrift) >= s.cfg.DriftInterval {
			lastDrift = s.now()
			if _, err := s.CheckPaymentMethods(ctx); err != nil && ctx.Err() == nil {
				s.log.WarnContext(ctx, "billing payment method comparison failed", "error", err)
			}
		}
		timer.Reset(s.cfg.Interval)
	}
}

// reconcile creates missing customers and brings the credit ledgers and the
// provider's balances together. A failed pass is logged, never fatal.
func (s *Service) reconcile(ctx context.Context) {
	if _, err := s.ProvisionMissing(ctx); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "billing customer provisioning pass failed", "error", err)
	}
	if _, err := s.ReconcileCredits(ctx); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "credit reconciliation failed", "error", err)
	}
}
