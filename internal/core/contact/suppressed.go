package contact

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// MoveForSuppression moves the contact of a suppressed address to the status
// the suppression implies (unsubscribed, bounced, complained). It is the one
// function every path that adds a suppression calls, in the same transaction
// (or store call) as the suppression, so the contact book never disagrees
// with the suppression list; TestEverySuppressionWriterMovesTheContact fails
// when a new path forgets it.
//
// A suppression of the transactional stream alone says nothing about
// marketing consent, and a reason that is a sender-side verdict (a virus
// sender) says nothing about the contact: both change nothing. An address
// without a contact, a nil store, or a move the status rules forbid change
// nothing either.
func MoveForSuppression(ctx context.Context, contacts ports.ContactStore, suppression *model.Suppression) error {
	status, moves := model.ContactStatusForSuppression(suppression.Reason)
	if !moves || suppression.Stream == model.StreamTransactional || contacts == nil {
		return nil
	}
	if _, err := contacts.SetContactStatusByEmail(ctx, suppression.OrgID, suppression.Email, status, suppression.CreatedAt); err != nil {
		return fmt.Errorf("contact: move for suppression: %w", err)
	}
	return nil
}
