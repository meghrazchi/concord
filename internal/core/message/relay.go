package message

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// SenderDirectory resolves mailbox senders (implemented by *inbox.Service).
type SenderDirectory interface {
	// ResolveSender returns the active mailbox of an envelope sender.
	// Errors: model.ErrNotFound when the address is not an active mailbox.
	ResolveSender(ctx context.Context, address string) (inbox.Sender, error)
}

// OrganizationReader reads organizations (ports.OrganizationStore).
type OrganizationReader interface {
	// GetOrganization returns the organization. Errors: model.ErrNotFound.
	GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error)
}

// EnableRelay makes RelayMessage available. The inbox service that resolves
// senders is built after the message service, so the relay is attached here,
// during wiring and before the service handles requests; until then
// RelayMessage fails with ErrUnavailable.
func (s *Service) EnableRelay(senders SenderDirectory, orgs OrganizationReader) {
	s.senders, s.orgs = senders, orgs
}

// RelayEnvelope is the SMTP envelope of a message relayed for a mailbox.
type RelayEnvelope struct {
	// MailFrom is the envelope sender: the mailbox.
	MailFrom string
	// RcptTo are the envelope recipients (1-50).
	RcptTo []string
	// IdempotencyKey is required (X-Concord-Idempotency-Key or Message-ID).
	IdempotencyKey string
}

// RelayMessage accepts a raw message that Stalwart relays for a mailbox
// user (docs/SMTP.md §9). The caller has been authenticated as the relay
// service; it names no tenant. The core
//
//  1. resolves the envelope sender to an active mailbox (the message is
//     attributed to that mailbox's organization, as transactional mail with
//     the send:tx scope and no credential),
//  2. refuses a suspended organization,
//  3. gives the principal the mailbox's address, so the policy BindingGate
//     (the one place that decides it) requires the From header and the
//     envelope sender to be the mailbox or an alias of the organization
//     that targets it,
//
// and then runs the same intake as SubmitMessage, including every policy
// gate. The principal keeps the smtp kind with no credential: it is built
// here, never authenticated, so the mailbox kind of an app password login
// (accepted only on SMTP submission RPCs) does not apply to it. Errors:
// UNAUTHORIZED_SCOPE when the sender is not an active mailbox or the From
// address is not allowed, SENDING_PAUSED for a suspended organization, and
// the errors of SubmitMessage.
func (s *Service) RelayMessage(ctx context.Context, env RelayEnvelope, body io.Reader) (Result, error) {
	if s.senders == nil || s.orgs == nil {
		return Result{}, fmt.Errorf("message: the mailbox relay is not configured: %w", model.ErrUnavailable)
	}
	mailFrom, err := model.NormalizeEmail(strings.TrimSpace(env.MailFrom))
	if err != nil {
		return Result{}, model.Invalid("mail_from", "must be a valid address")
	}
	sender, err := s.senders.ResolveSender(ctx, mailFrom)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return Result{}, &model.RejectionError{Reason: reason.UnauthorizedScope, Message: "the envelope sender is not an active mailbox"}
	case err != nil:
		return Result{}, fmt.Errorf("message: resolving the sender mailbox: %w", err)
	}
	org, err := s.orgs.GetOrganization(ctx, sender.OrgID)
	if err != nil {
		return Result{}, fmt.Errorf("message: relay organization: %w", err)
	}
	if org.TrustTier == model.TrustSuspended {
		return Result{}, &model.RejectionError{Reason: reason.SendingPaused, Message: "sending is suspended for this organization; contact support"}
	}
	principal := model.Principal{
		OrgID: sender.OrgID, Kind: model.CredentialSMTP, Scopes: []model.Scope{model.ScopeSendTx},
		MailboxID: sender.MailboxID, MailboxAddress: sender.Address,
	}
	return s.submitRaw(ctx, principal, Envelope{
		MailFrom: mailFrom, RcptTo: env.RcptTo, Stream: model.StreamTransactional, IdempotencyKey: env.IdempotencyKey,
	}, body)
}
