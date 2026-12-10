package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
)

// shareKey identifies a grant: the shared mailbox and its grantee.
type shareKey struct {
	mailbox, grantee model.MailboxID
}

// PutMailboxShare implements ports.InboxStore.
func (s *view) PutMailboxShare(ctx context.Context, orgID model.OrgID, share model.MailboxShare) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckMailboxShare(orgID, &share); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range []model.MailboxID{share.MailboxID, share.GranteeMailboxID} {
		m, ok := s.inbox.mailboxes[id]
		if !ok || m.OrgID != orgID || m.DomainID != share.DomainID {
			return notFound("mailbox")
		}
	}
	s.inbox.shares[shareKey{share.MailboxID, share.GranteeMailboxID}] = share
	return nil
}

// DeleteMailboxShare implements ports.InboxStore.
func (s *view) DeleteMailboxShare(ctx context.Context, orgID model.OrgID, mailboxID, granteeID model.MailboxID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := shareKey{mailboxID, granteeID}
	if share, ok := s.inbox.shares[key]; !ok || share.OrgID != orgID {
		return notFound("share")
	}
	delete(s.inbox.shares, key)
	return nil
}

// sharesWhere returns the grants of orgID that match, oldest first.
// It must be called with s.mu held.
func (s *view) sharesWhere(orgID model.OrgID, match func(*model.MailboxShare) bool) []model.MailboxShare {
	var out []model.MailboxShare
	for key := range s.inbox.shares {
		if share := s.inbox.shares[key]; share.OrgID == orgID && match(&share) {
			out = append(out, share)
		}
	}
	slices.SortFunc(out, func(a, b model.MailboxShare) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.MailboxID, b.MailboxID), cmp.Compare(a.GranteeMailboxID, b.GranteeMailboxID))
	})
	return out
}

// ListMailboxShares implements ports.InboxStore.
func (s *view) ListMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) ([]model.MailboxShare, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.sharesWhere(orgID, func(share *model.MailboxShare) bool { return share.MailboxID == mailboxID })
	return out[:min(len(out), model.MaxSharesPerMailbox)], nil
}

// ListSharesGrantedTo implements ports.InboxStore.
func (s *view) ListSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) ([]model.MailboxShare, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.sharesWhere(orgID, func(share *model.MailboxShare) bool { return share.GranteeMailboxID == granteeID })
	return out[:min(len(out), model.MaxSharesPerGrantee)], nil
}

// ListSharesOfMailboxes implements ports.InboxStore.
func (s *view) ListSharesOfMailboxes(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.MailboxShare, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	wanted := make(map[model.MailboxID]bool, len(mailboxIDs))
	for _, id := range mailboxIDs {
		wanted[id] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[model.MailboxID][]model.MailboxShare{}
	for _, share := range s.sharesWhere(orgID, func(share *model.MailboxShare) bool { return wanted[share.MailboxID] }) {
		out[share.MailboxID] = append(out[share.MailboxID], share)
	}
	return out, nil
}

// CountMailboxShares implements ports.InboxStore.
func (s *view) CountMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sharesWhere(orgID, func(share *model.MailboxShare) bool { return share.MailboxID == mailboxID })), nil
}

// CountSharesGrantedTo implements ports.InboxStore.
func (s *view) CountSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sharesWhere(orgID, func(share *model.MailboxShare) bool { return share.GranteeMailboxID == granteeID })), nil
}

// LockMailboxShares implements ports.InboxStore. Transactions are
// serialized, so only the mailbox is checked.
func (s *view) LockMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error {
	return s.LockMailboxAppPasswords(ctx, orgID, mailboxID)
}
