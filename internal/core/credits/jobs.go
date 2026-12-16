package credits

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ExpireResult is what one expiry pass did.
type ExpireResult struct {
	// Expired is the gifts the pass wrote an expiry entry for.
	Expired int
	// Failed is the gifts it could not expire; the next pass tries again.
	Failed int
}

// ExpireDue writes the expiry entry of every gift whose expiry has passed:
// what is left of the gift, capped by the balance, so credit already used
// is not taken back. A gift expires once, however often the pass runs or
// however many replicas run it (the entry's key is the gift's).
func (s *Service) ExpireDue(ctx context.Context) (ExpireResult, error) {
	var result ExpireResult
	after := model.ExpirableGift{}
	now := s.now()
	for {
		page, err := s.deps.Credits.ListExpiredCreditGifts(ctx, now, after, pageSize)
		if err != nil {
			s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("job", "expiry"), attribute.String("result", "error")))
			return result, fmt.Errorf("credits: list expired gifts: %w", err)
		}
		for _, gift := range page {
			expired, err := s.expireGift(ctx, gift, now)
			switch {
			case err != nil:
				result.Failed++
				s.log.WarnContext(ctx, "credit expiry failed for a gift", "error", err)
			case expired:
				result.Expired++
			}
		}
		if len(page) < pageSize {
			break
		}
		after = page[len(page)-1]
	}
	if result.Failed > 0 {
		s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("job", "expiry"), attribute.String("result", "error")))
		return result, fmt.Errorf("credits: %d gifts could not be expired", result.Failed)
	}
	s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("job", "expiry"), attribute.String("result", "ok")))
	s.lastExpiry.Store(now.Unix())
	return result, nil
}

// expireGift expires one gift and audits it in the organization's log in
// the same transaction; false means another pass did it first.
func (s *Service) expireGift(ctx context.Context, gift model.ExpirableGift, now time.Time) (bool, error) {
	id, err := s.newEntryID()
	if err != nil {
		return false, err
	}
	var created bool
	err = s.deps.Tx.InTenantTx(ctx, gift.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var expireErr error
		if _, created, expireErr = tx.Credits.ExpireCreditGift(ctx, gift.OrgID, gift.EntryID, id, now); expireErr != nil || !created {
			return expireErr //nolint:wrapcheck // wrapped below
		}
		if _, err := s.deps.Audit.RecordSystem(ctx, tx.Audit, gift.OrgID, audit.Entry{Action: ActionExpire, ResultReason: audit.ResultOK}); err != nil {
			return fmt.Errorf("audit %s: %w", ActionExpire, err)
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("expire gift: %w", err)
	}
	if created {
		s.expiries.Add(ctx, 1)
	}
	return created, nil
}

// CheckResult is what one consistency check found.
type CheckResult struct {
	// Ledgers is the organizations with a ledger.
	Ledgers int64
	// Mismatched is the organizations whose last balance_after differs from
	// the sum of their amounts.
	Mismatched int
	// MissingAudit is the staff gifts and reversals without an audit row.
	MissingAudit int64
}

// Healthy reports a ledger that adds up, with every staff entry audited.
func (r CheckResult) Healthy() bool { return r.Mismatched == 0 && r.MissingAudit == 0 }

// CheckLedgers verifies that every ledger adds up (the last balance_after is
// the sum of the amounts) and that every staff entry has its audit row, and
// sets the gauges the alerts read. A mismatch is logged with the number of
// organizations, never their balances. A check that cannot read its data
// changes no gauge but the failure counter.
func (s *Service) CheckLedgers(ctx context.Context) (CheckResult, error) {
	check, err := s.deps.Credits.CheckCreditLedgers(ctx, model.MaxCreditPage)
	if err != nil {
		s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("job", "consistency"), attribute.String("result", "error")))
		return CheckResult{}, fmt.Errorf("credits: check ledgers: %w", err)
	}
	result := CheckResult{Ledgers: check.Ledgers, Mismatched: len(check.Mismatched), MissingAudit: check.MissingAudit}
	s.ledgersChecked.Store(result.Ledgers)
	s.mismatched.Store(int64(result.Mismatched))
	s.missingAudit.Store(result.MissingAudit)
	s.lastCheck.Store(s.now().Unix())
	s.checks.Add(ctx, 1, metric.WithAttributes(attribute.String("job", "consistency"), attribute.String("result", "ok")))
	if !result.Healthy() {
		s.log.ErrorContext(ctx, "credit ledger check found a problem", "mismatched_organizations", result.Mismatched, "staff_entries_without_audit", result.MissingAudit)
	}
	return result, nil
}

// Run expires due gifts and checks the ledgers every Interval until ctx
// ends. A failed pass is logged and counted, never fatal: the next one
// retries.
func (s *Service) Run(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		if _, err := s.ExpireDue(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
			s.log.WarnContext(ctx, "credit expiry pass failed", "error", err)
		}
		if _, err := s.CheckLedgers(ctx); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "credit ledger check failed", "error", err)
		}
		timer.Reset(s.cfg.Interval)
	}
}
