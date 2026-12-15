package contact

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Limits of confirmation emails per contact: one every ten minutes and five
// a day, so the endpoint cannot be used to mail a person repeatedly.
var (
	confirmationBurstLimit = ports.RateLimit{Limit: 1, Window: 10 * time.Minute}
	confirmationDailyLimit = ports.RateLimit{Limit: 5, Window: 24 * time.Hour}
)

// Variables of a confirmation template.
const (
	// TemplateVarConfirmationURL is the link the contact clicks.
	TemplateVarConfirmationURL = "confirmation_url"
	// TemplateVarConfirmationExpires is when the link stops working (RFC 3339).
	TemplateVarConfirmationExpires = "confirmation_expires_at"
)

// errConfirmationMailOff is returned while the service cannot send mail.
var errConfirmationMailOff = &model.RejectionError{
	Reason:  reason.Unavailable,
	Message: "sending the confirmation email is not configured (CONCORD_UNSUBSCRIBE_SECRETS and CONCORD_UNSUBSCRIBE_BASE_URL)",
}

// ConfirmationMail is the email RequestConfirmation hands to the mailer. The
// mailer sends it on the transactional stream through the normal send path,
// so every policy gate applies.
type ConfirmationMail struct {
	// From is the sender, on a verified domain of the organization.
	From string
	// To is the contact's address.
	To string
	// Subject and Text are the built-in message; empty with TemplateSlug.
	Subject, Text string
	// TemplateSlug, when set, takes the subject and bodies from a template
	// rendered with Variables.
	TemplateSlug string
	// Variables are the values of the template.
	Variables map[string]any
	// IdempotencyKey is the key of the send; a fresh one per request.
	IdempotencyKey string
}

// ConfirmationMailer sends a confirmation email as the principal's
// organization (implemented in the composition root over the message
// service). It returns the ID of the accepted message and an error carrying
// the policy's reason when the message is refused.
type ConfirmationMailer interface {
	SendConfirmation(ctx context.Context, principal model.Principal, mail ConfirmationMail) (model.MessageID, error)
}

// ConfirmationRequest asks for the confirmation email of a pending contact.
type ConfirmationRequest struct {
	// ContactID is the contact; it must be pending.
	ContactID model.ContactID
	// From is the sender address on a verified domain.
	From string
	// TemplateSlug optionally names a published template to send instead of
	// the built-in text.
	TemplateSlug string
	// IdempotencyKey makes a retry return the first result (optional).
	IdempotencyKey string
}

// ConfirmationSent is the outcome of RequestConfirmation.
type ConfirmationSent struct {
	// MessageID is the confirmation message.
	MessageID model.MessageID
	// Expires is when the link in the email stops working.
	Expires time.Time
}

// RequestConfirmation sends the double opt-in email of a pending contact: a
// transactional message (a reply to the person's own sign-up that carries no
// promotion, docs/DELIVERABILITY.md and docs/COMPLIANCE.md) holding the link
// https://<edge host>/c/<token>. It goes through the normal send path, so the
// sender domain, suppressions, limits and content gates all apply. Requires
// contact:write and send:tx. At most one email per contact every ten minutes
// and five a day (RATE_LIMITED with retry_after). Errors: model.ErrNotFound;
// model.ErrConflict when the contact is not pending; SUPPRESSED for a
// suppressed address; UNAVAILABLE when confirmation mail is not configured;
// the send policy's rejections.
func (s *Service) RequestConfirmation(ctx context.Context, principal model.Principal, req ConfirmationRequest) (ConfirmationSent, error) {
	sent, err := s.handleConfirmationRequest(ctx, principal, req)
	s.count(ctx, "request_confirmation", err)
	return sent, err
}

func (s *Service) handleConfirmationRequest(ctx context.Context, principal model.Principal, req ConfirmationRequest) (ConfirmationSent, error) {
	if err := requireScope(principal, model.ScopeContactWrite); err != nil {
		return ConfirmationSent{}, err
	}
	if err := requireScope(principal, model.ScopeSendTx); err != nil {
		return ConfirmationSent{}, err
	}
	if s.d.Mailer == nil {
		return ConfirmationSent{}, errConfirmationMailOff
	}
	if strings.TrimSpace(req.From) == "" {
		return ConfirmationSent{}, model.Invalid("from", "is required")
	}
	hash := audit.RequestHash(string(req.ContactID), req.From, req.TemplateSlug)
	reservation, replayed, err := s.reserveConfirmation(ctx, principal.OrgID, req.IdempotencyKey, hash)
	if err != nil {
		return ConfirmationSent{}, err
	}
	if replayed != nil {
		return *replayed, nil
	}
	sent, err := s.sendConfirmation(ctx, principal, req)
	if err != nil {
		s.releaseConfirmation(ctx, principal.OrgID, reservation)
		return ConfirmationSent{}, err
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionRequestConfirm}); err != nil {
			return fmt.Errorf("contact: audit: %w", err)
		}
		if reservation == nil {
			return nil
		}
		return tx.Idempotency.Complete(ctx, principal.OrgID, *reservation, string(sent.MessageID),
			[]byte(strconv.FormatInt(sent.Expires.Unix(), 10)), s.d.Clock.Now(), model.IdempotencyTTL)
	})
	if err != nil {
		// The email is out; the reservation stays until it lapses, so a
		// retry with the key does not send a second one.
		return ConfirmationSent{}, err //nolint:wrapcheck // wrapped in the transaction
	}
	return sent, nil
}

// reserveConfirmation reserves the idempotency key; it returns the first
// result of a completed request with the same key instead.
func (s *Service) reserveConfirmation(ctx context.Context, orgID model.OrgID, key string, hash model.RequestHash) (*model.IdempotencyRecord, *ConfirmationSent, error) {
	if key == "" {
		return nil, nil, nil
	}
	if err := model.ValidateIdempotencyKey(key); err != nil {
		return nil, nil, fmt.Errorf("idempotency: %w", err)
	}
	record, reserved, err := s.d.Idempotency.Reserve(ctx, orgID, OperationConfirmation, key, hash, s.d.Clock.Now(), model.IdempotencyLease)
	if err != nil {
		return nil, nil, fmt.Errorf("idempotency reserve: %w", err)
	}
	if reserved {
		return &record, nil, nil
	}
	if record.State != model.IdempotencyCompleted {
		return nil, nil, audit.ErrInProgress
	}
	expires, parseErr := strconv.ParseInt(string(record.Response), 10, 64)
	if parseErr != nil {
		return nil, nil, fmt.Errorf("contact: stored confirmation: %w", parseErr)
	}
	return nil, &ConfirmationSent{MessageID: model.MessageID(record.ResourceID), Expires: time.Unix(expires, 0).UTC()}, nil
}

// releaseConfirmation frees the key after a failure so the client may retry
// at once.
func (s *Service) releaseConfirmation(ctx context.Context, orgID model.OrgID, record *model.IdempotencyRecord) {
	if record == nil {
		return
	}
	err := s.d.Idempotency.Release(context.WithoutCancel(ctx), orgID, *record)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		s.d.Logger.WarnContext(ctx, "releasing the confirmation idempotency key failed", "org_id", string(orgID), "error", err)
	}
}

func (s *Service) sendConfirmation(ctx context.Context, principal model.Principal, req ConfirmationRequest) (ConfirmationSent, error) {
	var address string
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		found, err := tx.Contacts.GetContact(ctx, principal.OrgID, req.ContactID)
		if err != nil {
			return fmt.Errorf("contact: confirmation: %w", err)
		}
		if found.Status != model.ContactPending {
			return fmt.Errorf("contact: only a pending contact confirms: %w", model.ErrConflict)
		}
		blocked, err := findMarketingSuppression(ctx, tx.Suppressions, principal.OrgID, found.Email)
		if err != nil {
			return err
		}
		if blocked != nil {
			return errSuppressedAddress
		}
		address = found.Email
		return nil
	})
	if err != nil {
		return ConfirmationSent{}, err //nolint:wrapcheck // wrapped in the transaction
	}
	if err := s.limitConfirmation(ctx, principal.OrgID, req.ContactID); err != nil {
		return ConfirmationSent{}, err
	}
	expires := s.d.Clock.Now().Add(ConfirmTokenTTL)
	token, err := s.d.Confirm.Encode(ConfirmToken{OrgID: principal.OrgID, ContactID: req.ContactID, Expires: expires})
	if err != nil {
		return ConfirmationSent{}, err
	}
	sendKey, err := s.newUUID("confirmation message")
	if err != nil {
		return ConfirmationSent{}, err
	}
	link := strings.TrimSuffix(s.d.ConfirmBaseURL, "/") + "/c/" + token
	mail := ConfirmationMail{From: req.From, To: address, TemplateSlug: req.TemplateSlug, IdempotencyKey: "confirm-" + sendKey.String()}
	if req.TemplateSlug != "" {
		mail.Variables = map[string]any{
			TemplateVarConfirmationURL: link, TemplateVarConfirmationExpires: expires.UTC().Format(time.RFC3339),
		}
	} else {
		mail.Subject, mail.Text = confirmationSubject, confirmationText(link, expires)
	}
	messageID, err := s.d.Mailer.SendConfirmation(ctx, principal, mail)
	if err != nil {
		return ConfirmationSent{}, fmt.Errorf("contact: confirmation email: %w", err)
	}
	return ConfirmationSent{MessageID: messageID, Expires: expires}, nil
}

// limitConfirmation spends one confirmation email of the contact's burst and
// daily allowance. The daily check comes second, so a refusal by the burst
// limit never uses up the day's allowance.
func (s *Service) limitConfirmation(ctx context.Context, orgID model.OrgID, id model.ContactID) error {
	for _, step := range []struct {
		name  string
		limit ports.RateLimit
	}{{"burst", confirmationBurstLimit}, {"day", confirmationDailyLimit}} {
		key := "org:" + string(orgID) + ":contact:" + string(id) + ":confirmation:" + step.name
		decision, err := s.d.Limiter.Allow(ctx, key, step.limit, 1)
		if err != nil {
			return fmt.Errorf("contact: rate limiter: %w", errors.Join(model.ErrUnavailable, err))
		}
		if !decision.Allowed {
			seconds := strconv.Itoa(max(1, int((decision.RetryAfter+time.Second-1)/time.Second)))
			return &model.RejectionError{
				Reason:   reason.RateLimited,
				Message:  "a confirmation email was sent to this contact recently; retry after " + seconds + " seconds",
				Metadata: map[string]string{"retry_after": seconds},
			}
		}
	}
	return nil
}

const confirmationSubject = "Please confirm your email address"

// confirmationText is the built-in confirmation message: it says what the
// person asked for, holds one link and promotes nothing.
func confirmationText(link string, expires time.Time) string {
	return "Someone, hopefully you, asked to receive email at this address.\n\n" +
		"To confirm, open this link:\n" + link + "\n\n" +
		"The link works until " + expires.UTC().Format("2006-01-02 15:04 MST") + ". " +
		"If this was not you, ignore this message: nothing happens until the address is confirmed.\n"
}
