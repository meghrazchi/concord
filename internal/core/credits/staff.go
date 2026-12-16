package credits

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// GrantInput is a staff gift credit.
type GrantInput struct {
	// OrgID is the organization that receives it.
	OrgID model.OrgID
	// Amount is positive, in the smallest currency unit.
	Amount int64
	// Reason says why, without personal data; Ticket references the support
	// ticket. Both are required.
	Reason, Ticket string
	// ExpiresAt is when the unused amount expires; zero for never.
	ExpiresAt time.Time
	// IdempotencyKey makes a repeated request add nothing.
	IdempotencyKey string
}

// ReverseInput is a staff reversal.
type ReverseInput struct {
	// OrgID is the organization of the entry.
	OrgID model.OrgID
	// EntryID is the gift or purchase to reverse.
	EntryID model.CreditEntryID
	// Reason and Ticket are required, like for a grant.
	Reason, Ticket string
	// IdempotencyKey makes a repeated request add nothing.
	IdempotencyKey string
}

// validateStaff checks the staff identity the way the settings overrides do.
func validateStaff(staff settings.Staff) error {
	if !model.ValidSettingActor(staff.ID) {
		return model.Invalid("staff_id", "must be 1 to 64 identifier characters")
	}
	if !staff.Role.Valid() {
		return model.ErrPermissionDenied
	}
	return nil
}

// requireAdmin admits the staff admin role, the only one that writes the
// ledger (ADR-027 addendum: support, abuse and sre read only).
func requireAdmin(staff settings.Staff) error {
	if err := validateStaff(staff); err != nil {
		return err
	}
	if staff.Role != settings.StaffAdmin {
		return model.ErrPermissionDenied
	}
	return nil
}

// maxGrant is the organization's effective billing.max_gift_credit_per_grant.
func (s *Service) maxGrant(ctx context.Context, org model.Organization) (int64, error) {
	effective, err := s.deps.Settings.Effective(ctx, org, settings.KeyMaxGiftCreditPerGrant)
	if err != nil {
		return 0, fmt.Errorf("credits: read %s: %w", settings.KeyMaxGiftCreditPerGrant, err)
	}
	limit, err := effective.Int64()
	if err != nil {
		return 0, fmt.Errorf("credits: %s: %w", settings.KeyMaxGiftCreditPerGrant, err)
	}
	return limit, nil
}

// Grant adds a gift credit. A repeated idempotency key returns the first
// entry and adds and audits nothing (created is false). The entry and its
// audit row commit together. Errors: ErrPermissionDenied (not the admin
// role), ErrNotFound (organization), ErrInvalid (amount, reason, ticket,
// expiry, key), CREDIT_GRANT_TOO_LARGE.
func (s *Service) Grant(ctx context.Context, staff settings.Staff, in GrantInput) (entry model.CreditEntry, created bool, err error) {
	if err := requireAdmin(staff); err != nil {
		return model.CreditEntry{}, false, err
	}
	if in.Amount <= 0 {
		return model.CreditEntry{}, false, model.Invalid("amount", "must be positive")
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, in.OrgID)
	if err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: get organization: %w", err)
	}
	limit, err := s.maxGrant(ctx, org)
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	if in.Amount > limit {
		return model.CreditEntry{}, false, model.Reject(reason.CreditGrantTooLarge, //nolint:wrapcheck // a rejection is returned as is
			fmt.Sprintf("a grant may add at most %d (billing.max_gift_credit_per_grant)", limit))
	}
	now := s.now()
	if !in.ExpiresAt.IsZero() && (!in.ExpiresAt.After(now) || in.ExpiresAt.After(now.Add(model.MaxCreditExpiryHorizon))) {
		return model.CreditEntry{}, false, model.Invalid("expires_at", "must be in the future and within five years")
	}
	id, err := s.newEntryID()
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	gift := model.CreditEntry{
		ID: id, Kind: model.CreditGift, Amount: in.Amount, ActorType: model.CreditActorStaff, Actor: staff.ID,
		Reason: in.Reason, Ticket: in.Ticket, ExpiresAt: in.ExpiresAt.UTC(), IdempotencyKey: in.IdempotencyKey, CreatedAt: now,
	}
	if err := gift.Validate(); err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: %w", err)
	}
	entry, created, err = s.appendWithAudit(ctx, in.OrgID, staff, ActionGrant, func(tx ports.Stores) (model.CreditEntry, bool, error) {
		return tx.Credits.AppendCreditEntry(ctx, in.OrgID, gift)
	})
	if err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: grant: %w", err)
	}
	if created {
		s.grants.Add(ctx, 1)
		s.log.InfoContext(ctx, "gift credit granted", "org_id", string(in.OrgID), "staff_id", staff.ID, "ticket", in.Ticket, "amount", in.Amount, "entry_id", string(entry.ID))
	}
	return entry, created, nil
}

// Reverse appends the reversal of a gift or purchase; the original is not
// changed. A repeated idempotency key returns the first reversal. Errors:
// ErrPermissionDenied, ErrNotFound (organization or entry), ErrInvalid,
// CREDIT_ENTRY_NOT_REVERSIBLE.
func (s *Service) Reverse(ctx context.Context, staff settings.Staff, in ReverseInput) (entry model.CreditEntry, created bool, err error) {
	if err := requireAdmin(staff); err != nil {
		return model.CreditEntry{}, false, err
	}
	if _, err := in.EntryID.UUID(); err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: %w", err)
	}
	if _, err := s.deps.Orgs.GetOrganization(ctx, in.OrgID); err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: get organization: %w", err)
	}
	id, err := s.newEntryID()
	if err != nil {
		return model.CreditEntry{}, false, err
	}
	reversal := model.CreditEntry{
		ID: id, Kind: model.CreditReversal, Reverses: in.EntryID, Amount: -1, ActorType: model.CreditActorStaff, Actor: staff.ID,
		Reason: in.Reason, Ticket: in.Ticket, IdempotencyKey: in.IdempotencyKey, CreatedAt: s.now(),
	}
	if err := reversal.Validate(); err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: %w", err)
	}
	entry, created, err = s.appendWithAudit(ctx, in.OrgID, staff, ActionReverse, func(tx ports.Stores) (model.CreditEntry, bool, error) {
		return tx.Credits.ReverseCreditEntry(ctx, in.OrgID, reversal)
	})
	if err != nil {
		return model.CreditEntry{}, false, fmt.Errorf("credits: reverse: %w", err)
	}
	if created {
		s.reversals.Add(ctx, 1, metric.WithAttributes(attribute.String("source", "staff")))
		s.log.InfoContext(ctx, "credit entry reversed", "org_id", string(in.OrgID), "staff_id", staff.ID, "ticket", in.Ticket, "entry_id", string(in.EntryID))
	}
	return entry, created, nil
}

// appendWithAudit writes an entry and, when it is new, the organization's
// audit row naming it, in one transaction: the check of the ledger finds
// every staff entry by that row.
func (s *Service) appendWithAudit(ctx context.Context, orgID model.OrgID, staff settings.Staff, action string,
	write func(tx ports.Stores) (model.CreditEntry, bool, error),
) (entry model.CreditEntry, created bool, err error) {
	err = s.deps.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		var writeErr error
		entry, created, writeErr = write(tx)
		if writeErr != nil || !created {
			return writeErr
		}
		_, auditErr := s.deps.Audit.RecordStaff(ctx, tx.Audit, orgID, staff.ID, audit.Entry{
			Action: action, ResultReason: audit.ResultOK, RequestID: model.CreditAuditRequestID(entry.ID),
		})
		return auditErr //nolint:wrapcheck // wrapped by the caller
	})
	return entry, created, err //nolint:wrapcheck // wrapped by the caller
}

// StaffLedger returns an organization's balance and one page of its ledger,
// newest first. Any staff role may read. Errors: ErrPermissionDenied (an
// unknown role), ErrNotFound, ErrInvalid.
func (s *Service) StaffLedger(ctx context.Context, staff settings.Staff, orgID model.OrgID, page model.PageRequest) (Overview, model.Page[model.CreditEntry], error) {
	if err := validateStaff(staff); err != nil {
		return Overview{}, model.Page[model.CreditEntry]{}, err
	}
	if _, err := s.deps.Orgs.GetOrganization(ctx, orgID); err != nil {
		return Overview{}, model.Page[model.CreditEntry]{}, fmt.Errorf("credits: get organization: %w", err)
	}
	entries, err := s.deps.Credits.ListCreditEntries(ctx, orgID, page)
	if err != nil {
		return Overview{}, model.Page[model.CreditEntry]{}, fmt.Errorf("credits: list: %w", err)
	}
	overview, err := s.overview(ctx, orgID)
	if err != nil {
		return Overview{}, model.Page[model.CreditEntry]{}, err
	}
	return overview, entries, nil
}
