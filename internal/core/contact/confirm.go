package contact

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// errConfirmationOff is returned while no keyring is configured.
var errConfirmationOff = &model.RejectionError{
	Reason:  reason.Unavailable,
	Message: "double opt-in confirmation is not configured (CONCORD_UNSUBSCRIBE_SECRETS)",
}

// errSuppressedAddress is returned when a contact asks to confirm an address
// that is suppressed for marketing mail.
var errSuppressedAddress = &model.RejectionError{
	Reason:  reason.Suppressed,
	Message: "the address is suppressed for marketing mail and cannot be subscribed",
}

// Confirmation is a confirmation link token and its expiry.
type Confirmation struct {
	// Token goes into the link the contact clicks (the edge serves
	// /c/{token}).
	Token string
	// Expires is when the link stops working.
	Expires time.Time
}

// IssueConfirmationToken seals the link token of a pending contact, for the
// customer's own confirmation email. Requires contact:write. Errors:
// model.ErrNotFound; model.ErrConflict when the contact is not pending;
// a rejection when confirmation is not configured.
func (s *Service) IssueConfirmationToken(ctx context.Context, principal model.Principal, id model.ContactID) (Confirmation, error) {
	confirmation, err := s.issue(ctx, principal, id)
	s.count(ctx, "issue_confirmation", err)
	return confirmation, err
}

func (s *Service) issue(ctx context.Context, principal model.Principal, id model.ContactID) (Confirmation, error) {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return Confirmation{}, err
	}
	if s.d.Confirm == nil {
		return Confirmation{}, errConfirmationOff
	}
	expires := s.d.Clock.Now().Add(ConfirmTokenTTL)
	token, err := s.d.Confirm.Encode(ConfirmToken{OrgID: principal.OrgID, ContactID: id, Expires: expires})
	if err != nil {
		return Confirmation{}, err
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		found, err := tx.Contacts.GetContact(ctx, principal.OrgID, id)
		if err != nil {
			return fmt.Errorf("contact: confirmation: %w", err)
		}
		if found.Status != model.ContactPending {
			return fmt.Errorf("contact: only a pending contact confirms: %w", model.ErrConflict)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionIssueConfirm}); err != nil {
			return fmt.Errorf("contact: audit: %w", err)
		}
		return nil
	})
	if err != nil {
		return Confirmation{}, err //nolint:wrapcheck // wrapped in the transaction
	}
	return Confirmation{Token: token, Expires: expires}, nil
}

// Confirm completes the double opt-in of the contact a token names: a
// pending contact becomes subscribed and records the confirmation time. A
// confirmed contact stays as it is (already=true). An unsubscribed, bounced
// or complained contact is not resubscribed by an old link (model.ErrConflict),
// and a suppressed address is refused. Errors: ErrInvalidConfirmToken (a
// model.ErrNotFound) for every bad or stale token or a contact that is gone.
func (s *Service) Confirm(ctx context.Context, token string) (already bool, err error) {
	already, err = s.confirmToken(ctx, token)
	s.count(ctx, "confirm", err)
	return already, err
}

func (s *Service) confirmToken(ctx context.Context, token string) (bool, error) {
	if s.d.Confirm == nil {
		return false, errConfirmationOff
	}
	now := s.d.Clock.Now()
	opened, err := s.d.Confirm.Decode(token, now)
	if err != nil {
		return false, err
	}
	var already bool
	err = s.d.Tx.InTenantTx(ctx, opened.OrgID, func(ctx context.Context, tx ports.Stores) error {
		found, err := tx.Contacts.GetContact(ctx, opened.OrgID, opened.ContactID)
		if err != nil {
			return err //nolint:wrapcheck // mapped below
		}
		switch found.Status {
		case model.ContactSubscribed:
			already = true
			return nil
		case model.ContactPending:
		default:
			return fmt.Errorf("contact: %s contact cannot confirm: %w", found.Status, model.ErrConflict)
		}
		blocked, err := findMarketingSuppression(ctx, tx.Suppressions, opened.OrgID, found.Email)
		if err != nil {
			return err
		}
		if blocked != nil {
			return errSuppressedAddress
		}
		if _, err := tx.Contacts.SetContactStatus(ctx, opened.OrgID, found.ID,
			model.ContactStatusChange{To: model.ContactSubscribed, At: now, ConfirmedAt: now}); err != nil {
			return err //nolint:wrapcheck // mapped below
		}
		_, err = s.d.Audit.RecordSystem(ctx, tx.Audit, opened.OrgID, audit.Entry{Action: ActionConfirm})
		return err //nolint:wrapcheck // mapped below
	})
	switch {
	case errors.Is(err, model.ErrNotFound):
		return false, ErrInvalidConfirmToken
	case err != nil:
		return false, fmt.Errorf("contact: confirm: %w", err)
	}
	return already, nil
}
