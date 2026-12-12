package inbox

import (
	"context"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Audit actions of the mailbox data requests (docs/COMPLIANCE.md §2). The
// request and its outcome are separate events, so the log shows who asked
// and when the mail was gone or the export ready.
const (
	ActionMailboxEraseRequest  = "inbox.mailbox_erase_request"
	ActionMailboxExportRequest = "inbox.mailbox_export_request"
	ActionMailboxEraseDone     = "inbox.mailbox_erase_done"
	ActionMailboxExportDone    = "inbox.mailbox_export_done"
	ActionMailboxExportExpired = "inbox.mailbox_export_expired"
	ActionMailboxDataFailed    = "inbox.mailbox_data_failed"
)

// requestAction is the audit action of a new request of a kind.
func requestAction(kind model.MailboxDataRequestKind) string {
	if kind == model.DataRequestErase {
		return ActionMailboxEraseRequest
	}
	return ActionMailboxExportRequest
}

// resultAction is the audit action of a reported outcome.
func resultAction(kind model.MailboxDataRequestKind, status model.MailboxDataRequestStatus) string {
	switch {
	case status == model.DataRequestFailed:
		return ActionMailboxDataFailed
	case status == model.DataRequestExpired:
		return ActionMailboxExportExpired
	case kind == model.DataRequestErase:
		return ActionMailboxEraseDone
	default:
		return ActionMailboxExportDone
	}
}

// RequestMailboxData asks concord-inbox to erase or export the mail of a
// mailbox (inbox:write). The mailbox, its address and its settings stay; an
// erase deletes the messages from the mail server and the search index, an
// export produces an mbox file with a download link that lives
// model.ExportLinkTTL. A request of the same kind that is still pending is
// returned instead of a second one, so retries are safe. Only a new request
// is audited.
func (s *Service) RequestMailboxData(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID string, kind model.MailboxDataRequestKind, key string) (model.MailboxDataRequest, error) {
	if err := requireScope(principal, model.ScopeInboxWrite); err != nil {
		return model.MailboxDataRequest{}, err
	}
	if err := validateKey(key); err != nil {
		return model.MailboxDataRequest{}, err
	}
	if !kind.Valid() {
		return model.MailboxDataRequest{}, model.Invalid("kind", "must be erase or export")
	}
	domain, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	mailboxID, err := model.ParseMailboxID(strings.TrimSpace(rawMailboxID))
	if err != nil {
		return model.MailboxDataRequest{}, fmt.Errorf("inbox: %w", err)
	}
	var stored model.MailboxDataRequest
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		u, err := s.d.IDs.NewUUID()
		if err != nil {
			return fmt.Errorf("inbox: new id: %w", err)
		}
		fresh := model.MailboxDataRequest{
			ID: model.NewMailboxDataRequestID(u), OrgID: principal.OrgID, DomainID: domain.ID, MailboxID: mailboxID,
			Kind: kind, Status: model.DataRequestPending, RequestedBy: principal.ActorID(), RequestedAt: s.now(),
		}
		if stored, err = tx.Inbox.CreateMailboxDataRequest(ctx, principal.OrgID, fresh); err != nil {
			return fmt.Errorf("inbox: request mailbox data: %w", err)
		}
		if stored.ID != fresh.ID {
			return nil // the request already waiting: nothing new to audit
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: requestAction(kind)})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.MailboxDataRequest{}, err //nolint:wrapcheck // errors are wrapped inside
	}
	return stored, nil
}

// GetMailboxDataRequest returns a request of a mailbox (inbox:read). The
// download link of a completed export is part of it until it expires.
func (s *Service) GetMailboxDataRequest(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID, rawRequestID string) (model.MailboxDataRequest, error) {
	domain, mailboxID, err := s.mailboxOfDomain(ctx, principal, model.ScopeInboxRead, rawDomainID, rawMailboxID)
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	id, err := model.ParseMailboxDataRequestID(strings.TrimSpace(rawRequestID))
	if err != nil {
		return model.MailboxDataRequest{}, fmt.Errorf("inbox: %w", err)
	}
	request, err := s.d.Inbox.GetMailboxDataRequest(ctx, principal.OrgID, mailboxID, id)
	if err != nil {
		return model.MailboxDataRequest{}, fmt.Errorf("inbox: get data request: %w", err)
	}
	if request.DomainID != domain.ID {
		return model.MailboxDataRequest{}, fmt.Errorf("inbox: get data request: %w", model.ErrNotFound)
	}
	return s.withoutExpiredLink(request), nil
}

// ListMailboxDataRequests lists a mailbox's erase and export requests,
// newest first (inbox:read).
func (s *Service) ListMailboxDataRequests(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID string, page model.PageRequest) (model.Page[model.MailboxDataRequest], error) {
	_, mailboxID, err := s.mailboxOfDomain(ctx, principal, model.ScopeInboxRead, rawDomainID, rawMailboxID)
	if err != nil {
		return model.Page[model.MailboxDataRequest]{}, err
	}
	out, err := s.d.Inbox.ListMailboxDataRequests(ctx, principal.OrgID, mailboxID, page)
	if err != nil {
		return model.Page[model.MailboxDataRequest]{}, fmt.Errorf("inbox: list data requests: %w", err)
	}
	for i := range out.Items {
		out.Items[i] = s.withoutExpiredLink(out.Items[i])
	}
	return out, nil
}

// mailboxOfDomain checks the scope, resolves the domain for the principal
// and checks the mailbox belongs to it.
func (s *Service) mailboxOfDomain(ctx context.Context, principal model.Principal, scope model.Scope, rawDomainID, rawMailboxID string) (model.Domain, model.MailboxID, error) {
	if err := requireScope(principal, scope); err != nil {
		return model.Domain{}, "", err
	}
	domain, err := s.domain(ctx, principal, rawDomainID)
	if err != nil {
		return model.Domain{}, "", err
	}
	mailboxID, err := model.ParseMailboxID(strings.TrimSpace(rawMailboxID))
	if err != nil {
		return model.Domain{}, "", fmt.Errorf("inbox: %w", err)
	}
	if _, err := s.d.Inbox.GetMailbox(ctx, principal.OrgID, domain.ID, mailboxID); err != nil {
		return model.Domain{}, "", fmt.Errorf("inbox: mailbox: %w", err)
	}
	return domain, mailboxID, nil
}

// withoutExpiredLink drops the download link of an export whose time has
// passed but whose file concord-inbox has not deleted yet: an expired link
// is never handed out.
func (s *Service) withoutExpiredLink(request model.MailboxDataRequest) model.MailboxDataRequest {
	if request.DownloadURL != "" && !request.ExpiresAt.After(s.d.Clock.Now()) {
		request.DownloadURL = ""
	}
	return request
}

// MailboxDataWork is a request concord-inbox has to act on with the address
// of the mailbox it concerns.
type MailboxDataWork struct {
	model.MailboxDataRequest
	// Address is the mailbox's full address.
	Address string
}

// ListDomainMailboxDataWork returns what concord-inbox has to do for a
// domain: the pending requests and the completed exports whose link has
// expired (inbox service token; the domain must belong to the named
// organization). Requests of a mailbox that no longer exists are skipped.
func (s *Service) ListDomainMailboxDataWork(ctx context.Context, rawOrgID, rawDomainID string) ([]MailboxDataWork, error) {
	domain, err := s.syncDomain(ctx, rawOrgID, rawDomainID)
	if err != nil {
		return nil, err
	}
	requests, err := s.d.Inbox.ListDomainMailboxDataWork(ctx, domain.OrgID, domain.ID, s.now(), model.MaxDataRequestWork)
	if err != nil {
		return nil, fmt.Errorf("inbox: list data work: %w", err)
	}
	work := make([]MailboxDataWork, 0, len(requests))
	for i := range requests {
		mailbox, err := s.d.Inbox.GetMailbox(ctx, domain.OrgID, domain.ID, requests[i].MailboxID)
		if err != nil {
			continue // deleted since: its requests went with it
		}
		work = append(work, MailboxDataWork{MailboxDataRequest: requests[i], Address: address(mailbox.LocalPart, domain.Name)})
	}
	return work, nil
}

// CompleteMailboxDataRequest records what concord-inbox did with a request
// (inbox service token) and audits it with the platform as the actor. It
// reports whether the outcome was recorded: a request that is not waiting
// for it (finished already) is left alone.
func (s *Service) CompleteMailboxDataRequest(ctx context.Context, rawOrgID, rawMailboxID, rawRequestID string, result model.MailboxDataResult) (bool, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	mailboxID, err := model.ParseMailboxID(strings.TrimSpace(rawMailboxID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	id, err := model.ParseMailboxDataRequestID(strings.TrimSpace(rawRequestID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	var applied bool
	err = s.d.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		request, err := tx.Inbox.GetMailboxDataRequest(ctx, orgID, mailboxID, id)
		if err != nil {
			return fmt.Errorf("inbox: get data request: %w", err)
		}
		if err := model.CheckExportExpiry(result, s.now()); err != nil {
			return fmt.Errorf("inbox: %w", err)
		}
		if applied, err = tx.Inbox.CompleteMailboxDataRequest(ctx, orgID, mailboxID, id, result, s.now()); err != nil {
			return fmt.Errorf("inbox: complete data request: %w", err)
		}
		if !applied {
			return nil
		}
		_, err = s.d.Audit.RecordSystem(ctx, tx.Audit, orgID, audit.Entry{Action: resultAction(request.Kind, result.Status)})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return false, err //nolint:wrapcheck // errors are wrapped inside
	}
	return applied, nil
}
