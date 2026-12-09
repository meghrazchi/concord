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
	// CanSendAs reports whether the mailbox may use from as its From
	// address: its own address or an alias that targets it.
	CanSendAs(ctx context.Context, sender inbox.Sender, from string) (bool, error)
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
//  3. checks that the From header is the mailbox or an alias that targets it,
//
// and then runs the same intake as SubmitMessage, including every policy
// gate. Errors: UNAUTHORIZED_SCOPE when the sender is not an active mailbox,
// DOMAIN_NOT_ALIGNED when the From address is not allowed, SENDING_PAUSED for
// a suspended organization, and the errors of SubmitMessage.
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
	principal := model.Principal{OrgID: sender.OrgID, Kind: model.CredentialSMTP, Scopes: []model.Scope{model.ScopeSendTx}}
	checkFrom := func(ctx context.Context, from string) error {
		allowed, err := s.senders.CanSendAs(ctx, sender, from)
		if err != nil {
			return fmt.Errorf("message: checking the From address: %w", err)
		}
		if !allowed {
			return &model.RejectionError{Reason: reason.DomainNotAligned, Message: "the From address must be the mailbox or an alias that targets it"}
		}
		return nil
	}
	return s.submitRaw(ctx, principal, Envelope{
		MailFrom: mailFrom, RcptTo: env.RcptTo, Stream: model.StreamTransactional, IdempotencyKey: env.IdempotencyKey,
	}, body, checkFrom)
}
