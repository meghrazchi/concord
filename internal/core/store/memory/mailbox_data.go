package memory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// dataRequest must be called with s.mu held.
func (s *view) dataRequest(orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID) (model.MailboxDataRequest, error) {
	r, ok := s.inbox.dataRequests[id]
	if !ok || r.OrgID != orgID || r.MailboxID != mailboxID {
		return model.MailboxDataRequest{}, notFound("data request")
	}
	return r, nil
}

// CreateMailboxDataRequest implements ports.InboxStore.
func (s *view) CreateMailboxDataRequest(ctx context.Context, orgID model.OrgID, request model.MailboxDataRequest) (model.MailboxDataRequest, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.MailboxDataRequest{}, err
	}
	if err := model.CheckMailboxDataRequest(orgID, &request); err != nil {
		return model.MailboxDataRequest{}, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.mailbox(orgID, request.DomainID, request.MailboxID); err != nil {
		return model.MailboxDataRequest{}, err
	}
	for id := range s.inbox.dataRequests {
		if other := s.inbox.dataRequests[id]; other.MailboxID == request.MailboxID && other.Kind == request.Kind && other.Status == model.DataRequestPending {
			return other, nil
		}
	}
	if _, dup := s.inbox.dataRequests[request.ID]; dup {
		return model.MailboxDataRequest{}, conflict("data request id")
	}
	s.inbox.dataRequests[request.ID] = request
	return request, nil
}

// GetMailboxDataRequest implements ports.InboxStore.
func (s *view) GetMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID) (model.MailboxDataRequest, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.MailboxDataRequest{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dataRequest(orgID, mailboxID, id)
}

// ListMailboxDataRequests implements ports.InboxStore.
func (s *view) ListMailboxDataRequests(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.MailboxDataRequest], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.MailboxDataRequest]{}, err
	}
	s.mu.RLock()
	var items []model.MailboxDataRequest
	for id := range s.inbox.dataRequests {
		if r := s.inbox.dataRequests[id]; r.OrgID == orgID && r.MailboxID == mailboxID {
			items = append(items, r)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(r model.MailboxDataRequest) sortKey { return sortKey{r.RequestedAt, string(r.ID)} }, true, page)
}

// ListDomainMailboxDataWork implements ports.InboxStore.
func (s *view) ListDomainMailboxDataWork(ctx context.Context, orgID model.OrgID, domainID model.DomainID, now time.Time, limit int) ([]model.MailboxDataRequest, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	var work []model.MailboxDataRequest
	for id := range s.inbox.dataRequests {
		r := s.inbox.dataRequests[id]
		due := r.Status == model.DataRequestPending ||
			(r.Status == model.DataRequestCompleted && r.Kind == model.DataRequestExport && !r.ExpiresAt.After(now))
		if r.OrgID == orgID && r.DomainID == domainID && due {
			work = append(work, r)
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(work, func(a, b model.MailboxDataRequest) int {
		if c := a.RequestedAt.Compare(b.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.ID), string(b.ID))
	})
	if limit > 0 && len(work) > limit {
		work = work[:limit]
	}
	return work, nil
}

// CompleteMailboxDataRequest implements ports.InboxStore.
func (s *view) CompleteMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID, result model.MailboxDataResult, completedAt time.Time) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.dataRequest(orgID, mailboxID, id)
	if err != nil {
		return false, err
	}
	if err := model.CheckMailboxDataResult(cur.Kind, result); err != nil {
		return false, fmt.Errorf("memory: %w", err)
	}
	switch {
	case result.Status == model.DataRequestExpired && cur.Status == model.DataRequestCompleted:
		cur.Status, cur.DownloadURL = model.DataRequestExpired, ""
	case result.Status != model.DataRequestExpired && cur.Status == model.DataRequestPending:
		cur.Status, cur.CompletedAt, cur.MessageCount, cur.SizeBytes = result.Status, completedAt, result.MessageCount, result.SizeBytes
		cur.DownloadURL, cur.ExpiresAt, cur.FailureCode = result.DownloadURL, result.ExpiresAt, result.FailureCode
	default:
		return false, nil
	}
	s.inbox.dataRequests[id] = cur
	return true, nil
}
