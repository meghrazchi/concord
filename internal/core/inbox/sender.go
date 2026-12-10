package inbox

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Sender is an active mailbox whose outbound mail the relay accepts.
type Sender struct {
	// OrgID is the organization that owns the mailbox; the relayed message
	// is attributed to it.
	OrgID model.OrgID
	// MailboxID is the mailbox.
	MailboxID model.MailboxID
	// Address is the mailbox's canonical address.
	Address string
}

// ResolveSender resolves an envelope sender to an active mailbox of a domain
// with inbound mail enabled. The organization comes from the mailbox's
// domain, never from the caller. Errors: model.ErrNotFound for an address
// that is not an active mailbox (unknown domain, mailboxes not enabled on
// it, unknown or deactivated mailbox, or an alias, which is not a login).
func (s *Service) ResolveSender(ctx context.Context, rawAddress string) (Sender, error) {
	local, dom, ok := parseRecipient(rawAddress)
	if !ok {
		return Sender{}, fmt.Errorf("inbox: sender: %w", model.ErrNotFound)
	}
	domain, err := s.d.Domains.LookupDomainByName(ctx, dom)
	if err != nil {
		return Sender{}, fmt.Errorf("inbox: sender domain: %w", err)
	}
	settings, err := s.d.Inbox.GetInboundSettings(ctx, domain.OrgID, domain.ID)
	if err != nil {
		return Sender{}, fmt.Errorf("inbox: sender settings: %w", err)
	}
	if !settings.Enabled {
		return Sender{}, fmt.Errorf("inbox: sender: %w", model.ErrNotFound)
	}
	mailbox, err := s.d.Inbox.GetMailboxByLocalPart(ctx, domain.OrgID, domain.ID, local)
	if err != nil {
		return Sender{}, fmt.Errorf("inbox: sender mailbox: %w", err)
	}
	if !mailbox.Active {
		return Sender{}, fmt.Errorf("inbox: sender: %w", model.ErrNotFound)
	}
	return Sender{OrgID: domain.OrgID, MailboxID: mailbox.ID, Address: mailbox.LocalPart + "@" + dom}, nil
}
