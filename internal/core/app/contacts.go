package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/certificate"
	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// addContacts serves ContactService and builds the import runner Start runs.
// Double opt-in tokens are sealed with the unsubscribe keyring
// (CONCORD_UNSUBSCRIBE_SECRETS); without it contacts still work, new
// unknown-provenance contacts wait in pending, and confirmation is off.
func (c *Core) addContacts(cfg Config, drivers Drivers, services *rpc.Services, keyring *unsubscribe.Codec, msgs sender, limiter ports.RateLimiter,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if drivers.Blobs == nil || drivers.Stores.Contacts == nil {
		return nil
	}
	deps := contact.Deps{
		Tx: drivers.Tx, Idempotency: drivers.Stores.Idempotency, IDs: ids, Clock: clk, Audit: rec, Blobs: drivers.Blobs, Logger: log, Meter: drivers.Meter,
	}
	if keyring != nil {
		confirm, err := contact.NewConfirmCodec(keyring)
		if err != nil {
			return fmt.Errorf("app: contact confirmation: %w", err)
		}
		deps.Confirm = confirm
		// Concord sends the confirmation email itself when the edge host is
		// known and a rate limiter keeps one contact from being mailed
		// repeatedly.
		if base := strings.TrimSpace(cfg.UnsubscribeBaseURL); base != "" && msgs != nil && limiter != nil {
			deps.Mailer, deps.Limiter, deps.ConfirmBaseURL = confirmationMailer{send: msgs}, limiter, base
		}
	}
	svc, err := contact.NewService(deps)
	if err != nil {
		return fmt.Errorf("app: contacts: %w", err)
	}
	c.Contacts = svc
	services.Contacts = rpc.NewContactHandler(svc, log)
	c.ContactImports, err = contact.NewRunner(contact.RunnerDeps{
		Contacts: drivers.Stores.Contacts, Tx: drivers.Tx, Blobs: drivers.Blobs, IDs: ids, Clock: clk, Logger: log, Meter: drivers.Meter,
	}, contact.RunnerConfig{})
	if err != nil {
		return fmt.Errorf("app: contact imports: %w", err)
	}
	return nil
}

// addContactsAndEdge serves ContactService, then EdgeService, which confirms
// contacts through the contact use case.
func (c *Core) addContactsAndEdge(cfg Config, services *rpc.Services, drivers Drivers, doms *domain.Service, certs *certificate.Service,
	codec *unsubscribe.Codec, trackingSvc *tracking.Service, msgs sender, limiter ports.RateLimiter, ids ports.IDGenerator, clk clock.Clock,
	rec *audit.Recorder, log *slog.Logger,
) error {
	if err := c.addContacts(cfg, drivers, services, codec, msgs, limiter, ids, clk, rec, log); err != nil {
		return err
	}
	return c.addEdgeService(cfg, services, drivers, doms, certs, codec, trackingSvc, c.Contacts, ids, clk, rec, log)
}

// confirmationMailer sends the double opt-in email through the normal
// message path as the caller's organization, on the transactional stream, so
// it passes the send policy (sender domain, suppressions, limits, content)
// like any other message.
type confirmationMailer struct{ send sender }

// SendConfirmation implements contact.ConfirmationMailer.
func (m confirmationMailer) SendConfirmation(ctx context.Context, principal model.Principal, mail contact.ConfirmationMail) (model.MessageID, error) {
	result, err := m.send.SendMessage(rpc.WithPrincipal(ctx, principal), &message.SendRequest{
		From: mail.From, To: []string{mail.To}, Subject: mail.Subject, Text: mail.Text,
		TemplateSlug: mail.TemplateSlug, Variables: mail.Variables,
		IdempotencyKey: mail.IdempotencyKey, Stream: model.StreamTransactional, Tags: []string{"concord.contact-confirmation"},
	})
	if err != nil {
		return "", fmt.Errorf("send: %w", err)
	}
	for _, recipient := range result.Recipients {
		if recipient.Status != model.RecipientQueued {
			return "", &model.RejectionError{Reason: recipient.Reason, Message: "the confirmation email was not accepted for this address"}
		}
	}
	return result.MessageID, nil
}
