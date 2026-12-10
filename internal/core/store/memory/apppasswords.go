package memory

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// ownsMailbox must be called with s.mu held.
func (s *view) ownsMailbox(orgID model.OrgID, id model.MailboxID) bool {
	m, ok := s.inbox.mailboxes[id]
	return ok && m.OrgID == orgID
}

// appPassword must be called with s.mu held.
func (s *view) appPassword(orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID) (model.AppPassword, error) {
	a, ok := s.inbox.appPasswords[id]
	if !ok || a.OrgID != orgID || a.MailboxID != mailboxID {
		return model.AppPassword{}, notFound("app password")
	}
	return a, nil
}

// CreateAppPassword implements ports.InboxStore.
func (s *view) CreateAppPassword(ctx context.Context, orgID model.OrgID, apw model.AppPassword) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckAppPassword(orgID, &apw); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ownsMailbox(orgID, apw.MailboxID) {
		return notFound("mailbox")
	}
	if _, dup := s.inbox.appPasswords[apw.ID]; dup {
		return conflict("app password id")
	}
	for id := range s.inbox.appPasswords {
		if other := s.inbox.appPasswords[id]; other.MailboxID == apw.MailboxID && other.KeyID == apw.KeyID {
			return conflict("app password key id")
		}
	}
	s.inbox.appPasswords[apw.ID] = apw
	return nil
}

// GetAppPassword implements ports.InboxStore.
func (s *view) GetAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID) (model.AppPassword, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.AppPassword{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.appPassword(orgID, mailboxID, id)
}

// GetAppPasswordByKeyID implements ports.InboxStore.
func (s *view) GetAppPasswordByKeyID(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, keyID string) (model.AppPassword, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.AppPassword{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id := range s.inbox.appPasswords {
		if apw := s.inbox.appPasswords[id]; apw.OrgID == orgID && apw.MailboxID == mailboxID && apw.KeyID == keyID {
			return apw, nil
		}
	}
	return model.AppPassword{}, notFound("app password")
}

// ListAppPasswords implements ports.InboxStore.
func (s *view) ListAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.AppPassword], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	s.mu.RLock()
	var items []model.AppPassword
	for id := range s.inbox.appPasswords {
		if apw := s.inbox.appPasswords[id]; apw.OrgID == orgID && apw.MailboxID == mailboxID {
			items = append(items, apw)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(apw model.AppPassword) sortKey { return sortKey{apw.CreatedAt, string(apw.ID)} }, true, page)
}

// LockMailboxAppPasswords implements ports.InboxStore. Transactions are
// serialized, so only the mailbox is checked.
func (s *view) LockMailboxAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.ownsMailbox(orgID, mailboxID) {
		return notFound("mailbox")
	}
	return nil
}

// CountActiveAppPasswords implements ports.InboxStore.
func (s *view) CountActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for id := range s.inbox.appPasswords {
		if apw := s.inbox.appPasswords[id]; apw.OrgID == orgID && apw.MailboxID == mailboxID && !apw.Revoked() {
			n++
		}
	}
	return n, nil
}

// RevokeAppPassword implements ports.InboxStore.
func (s *view) RevokeAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID, when time.Time) (model.AppPassword, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.AppPassword{}, err
	}
	if err := requireTime("revoked_at", when); err != nil {
		return model.AppPassword{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.appPassword(orgID, mailboxID, id)
	if err != nil {
		return model.AppPassword{}, err
	}
	if !a.Revoked() {
		a.RevokedAt = when
		s.inbox.appPasswords[id] = a
	}
	return a, nil
}

// TouchAppPassword implements ports.InboxStore.
func (s *view) TouchAppPassword(ctx context.Context, orgID model.OrgID, id model.AppPasswordID, when time.Time) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.inbox.appPasswords[id]
	if !ok || a.OrgID != orgID {
		return notFound("app password")
	}
	if when.After(a.LastUsedAt) {
		a.LastUsedAt = when
		s.inbox.appPasswords[id] = a
	}
	return nil
}

// ListActiveAppPasswords implements ports.InboxStore.
func (s *view) ListActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.AppPassword, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	wanted := make(map[model.MailboxID]bool, len(mailboxIDs))
	for _, id := range mailboxIDs {
		wanted[id] = true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[model.MailboxID][]model.AppPassword{}
	for id := range s.inbox.appPasswords {
		if apw := s.inbox.appPasswords[id]; apw.OrgID == orgID && wanted[apw.MailboxID] && !apw.Revoked() {
			out[apw.MailboxID] = append(out[apw.MailboxID], apw)
		}
	}
	return out, nil
}
