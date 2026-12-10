package inbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions of shared mailboxes.
const (
	ActionMailboxShareGrant  = "inbox.mailbox_share_grant"
	ActionMailboxShareRevoke = "inbox.mailbox_share_revoke"
)

// PutMailboxShareInput describes a grant.
type PutMailboxShareInput struct {
	// DomainID is the domain of both mailboxes.
	DomainID string
	// MailboxID is the shared mailbox.
	MailboxID string
	// GranteeMailboxID is the mailbox that may open it.
	GranteeMailboxID string
	// Rights is "read" or "read_write".
	Rights string
}

// parseMailboxIDs parses the two mailbox IDs of a share call.
func parseMailboxIDs(rawMailboxID, rawGranteeID string) (shared, grantee model.MailboxID, err error) {
	if shared, err = model.ParseMailboxID(strings.TrimSpace(rawMailboxID)); err != nil {
		return "", "", fmt.Errorf("inbox: %w", err)
	}
	if grantee, err = model.ParseMailboxID(strings.TrimSpace(rawGranteeID)); err != nil {
		return "", "", fmt.Errorf("inbox: %w", err)
	}
	return shared, grantee, nil
}

// PutMailboxShare lets a mailbox open another mailbox of the same domain
// (inbox:write), or changes the rights of an existing grant. It is
// idempotent: the same grant again changes nothing. Only the organization's
// own mailboxes of one domain can be shared: another organization's or
// another domain's mailbox is NOT_FOUND, so a grant never crosses a tenant.
// A shared mailbox has at most model.MaxSharesPerMailbox grants and a
// mailbox holds at most model.MaxSharesPerGrantee (QUOTA_EXCEEDED).
//
// The mail server applies the grant at the next reconcile, and the webmail
// proxy lets the grantee open the mailbox within the sign-in cache window
// (30 seconds by default).
func (s *Service) PutMailboxShare(ctx context.Context, principal model.Principal, in PutMailboxShareInput) (model.MailboxShare, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return model.MailboxShare{}, err
	}
	rights, err := model.ParseShareRights(in.Rights)
	if err != nil {
		return model.MailboxShare{}, err //nolint:wrapcheck // a validation error
	}
	sharedID, granteeID, err := parseMailboxIDs(in.MailboxID, in.GranteeMailboxID)
	if err != nil {
		return model.MailboxShare{}, err
	}
	if sharedID == granteeID {
		return model.MailboxShare{}, model.Invalid("grantee_mailbox_id", "a mailbox cannot be shared with itself")
	}
	domain, err := s.domain(ctx, principal, in.DomainID)
	if err != nil {
		return model.MailboxShare{}, err
	}
	share := model.MailboxShare{
		OrgID: principal.OrgID, DomainID: domain.ID, MailboxID: sharedID, GranteeMailboxID: granteeID, Rights: rights, CreatedAt: s.now(),
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		return s.putMailboxShareInTx(ctx, tx, principal, share)
	})
	if err != nil {
		return model.MailboxShare{}, err //nolint:wrapcheck // errors are wrapped inside
	}
	return share, nil
}

func (s *Service) putMailboxShareInTx(ctx context.Context, tx ports.Stores, principal model.Principal, share model.MailboxShare) error {
	if err := tx.Inbox.LockMailboxShares(ctx, principal.OrgID, share.MailboxID); err != nil {
		return fmt.Errorf("inbox: lock mailbox: %w", err)
	}
	existing, err := tx.Inbox.ListMailboxShares(ctx, principal.OrgID, share.MailboxID)
	if err != nil {
		return fmt.Errorf("inbox: list shares: %w", err)
	}
	isNew := true
	for i := range existing {
		if existing[i].GranteeMailboxID == share.GranteeMailboxID {
			isNew = false
			if existing[i].Rights == share.Rights {
				return nil // the same grant again: nothing changes, nothing is audited
			}
		}
	}
	if isNew {
		if len(existing) >= model.MaxSharesPerMailbox {
			return &model.RejectionError{Reason: reason.QuotaExceeded, Message: "a mailbox can be shared with at most 50 mailboxes; revoke one first"}
		}
		held, err := tx.Inbox.CountSharesGrantedTo(ctx, principal.OrgID, share.GranteeMailboxID)
		if err != nil {
			return fmt.Errorf("inbox: count shares: %w", err)
		}
		if held >= model.MaxSharesPerGrantee {
			return &model.RejectionError{Reason: reason.QuotaExceeded, Message: "a mailbox can open at most 50 shared mailboxes; revoke one first"}
		}
	}
	if err := tx.Inbox.PutMailboxShare(ctx, principal.OrgID, share); err != nil {
		return fmt.Errorf("inbox: put share: %w", err)
	}
	_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionMailboxShareGrant})
	return err //nolint:wrapcheck // audit errors are already wrapped
}

// DeleteMailboxShare revokes a grant (inbox:write). NOT_FOUND when the pair
// has no grant. The grantee stops opening the mailbox in the webmail proxy
// within the sign-in cache window, and in the mail server at the next
// reconcile.
func (s *Service) DeleteMailboxShare(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID, rawGranteeID string) error {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return err
	}
	sharedID, granteeID, err := parseMailboxIDs(rawMailboxID, rawGranteeID)
	if err != nil {
		return err
	}
	domain, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return err
	}
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		shared, err := tx.Inbox.GetMailbox(ctx, principal.OrgID, domain.ID, sharedID)
		if err != nil {
			return fmt.Errorf("inbox: get mailbox: %w", err)
		}
		if err := tx.Inbox.DeleteMailboxShare(ctx, principal.OrgID, shared.ID, granteeID); err != nil {
			return fmt.Errorf("inbox: delete share: %w", err)
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionMailboxShareRevoke})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
}

// ListMailboxShares lists the grants of a shared mailbox (inbox:read),
// oldest first.
func (s *Service) ListMailboxShares(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID string) ([]model.MailboxShare, error) {
	if err := requireScope(principal, model.ScopeInboxRead); err != nil {
		return nil, err
	}
	mailbox, err := s.mailbox(ctx, principal, rawDomainID, rawMailboxID)
	if err != nil {
		return nil, err
	}
	shares, err := s.d.Inbox.ListMailboxShares(ctx, principal.OrgID, mailbox.ID)
	if err != nil {
		return nil, fmt.Errorf("inbox: list shares: %w", err)
	}
	return shares, nil
}

// SharedAccess is a mailbox another mailbox may open.
type SharedAccess struct {
	// Address is the shared mailbox's address.
	Address string
	// Rights is what the grantee may do in it.
	Rights model.ShareRights
}

// SharedAccessOf returns the mailboxes the mailbox principal may open
// besides its own, with the rights of each: the grants of the principal's
// mailbox whose shared mailbox is active. This is the answer the webmail
// proxy needs and may not decide for itself (ADR-013); it reads the
// principal's own grants only, from the tenant the principal belongs to.
// A principal that is not a mailbox has none.
func (s *Service) SharedAccessOf(ctx context.Context, principal model.Principal) ([]SharedAccess, error) {
	if principal.Kind != model.CredentialMailbox || principal.OrgID == "" || principal.MailboxID == "" {
		return nil, nil
	}
	shares, err := s.d.Inbox.ListSharesGrantedTo(ctx, principal.OrgID, principal.MailboxID)
	if err != nil {
		return nil, fmt.Errorf("inbox: list shares: %w", model.ErrUnavailable)
	}
	if len(shares) == 0 {
		return nil, nil
	}
	// All of a mailbox's grants are on its own domain.
	domain, err := s.d.Domains.GetDomain(ctx, principal.OrgID, shares[0].DomainID)
	if err != nil {
		return nil, fmt.Errorf("inbox: shared access domain: %w", model.ErrUnavailable)
	}
	out := make([]SharedAccess, 0, len(shares))
	for i := range shares {
		shared, err := s.d.Inbox.GetMailbox(ctx, principal.OrgID, shares[i].DomainID, shares[i].MailboxID)
		if errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inbox: shared access mailbox: %w", model.ErrUnavailable)
		}
		if !shared.Active {
			continue
		}
		out = append(out, SharedAccess{Address: address(shared.LocalPart, domain.Name), Rights: shares[i].Rights})
	}
	return out, nil
}
