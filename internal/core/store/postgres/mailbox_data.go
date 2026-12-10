//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func toMailboxDataRequest(r *storedb.MailboxDataRequest) model.MailboxDataRequest {
	return model.MailboxDataRequest{
		ID: model.NewMailboxDataRequestID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID),
		DomainID: model.NewDomainID(model.UUID(r.DomainID)), MailboxID: model.NewMailboxID(model.UUID(r.MailboxID)),
		Kind: model.MailboxDataRequestKind(r.Kind), Status: model.MailboxDataRequestStatus(r.Status),
		RequestedBy: r.RequestedBy, RequestedAt: utc(r.RequestedAt), CompletedAt: optionalTime(r.CompletedAt),
		MessageCount: r.MessageCount, SizeBytes: r.SizeBytes, DownloadURL: derefString(r.DownloadUrl),
		ExpiresAt: optionalTime(r.ExpiresAt), FailureCode: derefString(r.FailureCode),
	}
}

// CreateMailboxDataRequest implements ports.InboxStore. The insert selects
// the mailbox of the tenant and the domain, so another tenant's mailbox
// yields no row; a pending request of the same kind makes the insert do
// nothing and is returned instead.
func (v *view) CreateMailboxDataRequest(ctx context.Context, orgID model.OrgID, request model.MailboxDataRequest) (model.MailboxDataRequest, error) {
	if err := v.scope(orgID); err != nil {
		return model.MailboxDataRequest{}, err
	}
	if err := model.CheckMailboxDataRequest(orgID, &request); err != nil {
		return model.MailboxDataRequest{}, err
	}
	org, dom, err := domainKey(orgID, request.DomainID)
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	mbx, err := fromModel(request.MailboxID.UUID())
	if err != nil {
		return model.MailboxDataRequest{}, notFound("mailbox")
	}
	id, err := fromModel(request.ID.UUID())
	if err != nil {
		return model.MailboxDataRequest{}, model.Invalid("id", "malformed request id")
	}
	var row storedb.MailboxDataRequest
	err = v.tenantCall(ctx, "create mailbox data request", orgID, true, func(queries *storedb.Queries) error {
		n, err := queries.CreateMailboxDataRequest(ctx, storedb.CreateMailboxDataRequestParams{
			ID: id, Kind: string(request.Kind), RequestedBy: request.RequestedBy, RequestedAt: request.RequestedAt,
			OrgID: org, DomainID: dom, MailboxID: mbx,
		})
		if err != nil {
			return err
		}
		if n == 1 {
			row, err = queries.GetMailboxDataRequest(ctx, storedb.GetMailboxDataRequestParams{OrgID: org, MailboxID: mbx, ID: id})
			return err
		}
		row, err = queries.GetPendingMailboxDataRequest(ctx, storedb.GetPendingMailboxDataRequestParams{OrgID: org, DomainID: dom, MailboxID: mbx, Kind: string(request.Kind)})
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("mailbox") // the insert found no mailbox of the tenant and no request waits
		}
		return err
	})
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	return toMailboxDataRequest(&row), nil
}

// GetMailboxDataRequest implements ports.InboxStore.
func (v *view) GetMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID) (model.MailboxDataRequest, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	requestID, err := fromModel(id.UUID())
	if err != nil {
		return model.MailboxDataRequest{}, notFound("data request")
	}
	var row storedb.MailboxDataRequest
	err = v.tenantCall(ctx, "get mailbox data request", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetMailboxDataRequest(ctx, storedb.GetMailboxDataRequestParams{OrgID: org, MailboxID: mbx, ID: requestID})
		return err
	})
	if err != nil {
		return model.MailboxDataRequest{}, err
	}
	return toMailboxDataRequest(&row), nil
}

// ListMailboxDataRequests implements ports.InboxStore.
func (v *view) ListMailboxDataRequests(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.MailboxDataRequest], error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.Page[model.MailboxDataRequest]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.MailboxDataRequest]{}, err
	}
	var rows []storedb.MailboxDataRequest
	err = v.tenantCall(ctx, "list mailbox data requests", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListMailboxDataRequests(ctx, storedb.ListMailboxDataRequestsParams{
			OrgID: org, MailboxID: mbx, BeforeRequestedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.MailboxDataRequest]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.MailboxDataRequest) cursor { return cursor{r.RequestedAt, r.ID} },
		func(r storedb.MailboxDataRequest) model.MailboxDataRequest { return toMailboxDataRequest(&r) }), nil
}

// ListDomainMailboxDataWork implements ports.InboxStore.
func (v *view) ListDomainMailboxDataWork(ctx context.Context, orgID model.OrgID, domainID model.DomainID, now time.Time, limit int) ([]model.MailboxDataRequest, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return nil, err
	}
	limit = min(max(limit, 1), model.MaxDataRequestWork)
	var rows []storedb.MailboxDataRequest
	err = v.tenantCall(ctx, "list mailbox data work", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListDomainMailboxDataWork(ctx, storedb.ListDomainMailboxDataWorkParams{
			OrgID: org, DomainID: dom, Now: &now, RowLimit: int32(limit), //nolint:gosec // G115: limit <= model.MaxDataRequestWork
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	work := make([]model.MailboxDataRequest, 0, len(rows))
	for i := range rows {
		work = append(work, toMailboxDataRequest(&rows[i]))
	}
	return work, nil
}

// CompleteMailboxDataRequest implements ports.InboxStore. The request is
// read first for its kind, which decides what a valid result is.
func (v *view) CompleteMailboxDataRequest(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.MailboxDataRequestID, result model.MailboxDataResult, completedAt time.Time) (bool, error) {
	current, err := v.GetMailboxDataRequest(ctx, orgID, mailboxID, id)
	if err != nil {
		return false, err
	}
	if err := model.CheckMailboxDataResult(current.Kind, result); err != nil {
		return false, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return false, err
	}
	requestID, err := fromModel(id.UUID())
	if err != nil {
		return false, notFound("data request")
	}
	applied := false
	err = v.tenantCall(ctx, "complete mailbox data request", orgID, true, func(q *storedb.Queries) error {
		var n int64
		var err error
		if result.Status == model.DataRequestExpired {
			n, err = q.ExpireMailboxDataRequest(ctx, storedb.ExpireMailboxDataRequestParams{OrgID: org, ID: requestID})
		} else {
			n, err = q.CompleteMailboxDataRequest(ctx, storedb.CompleteMailboxDataRequestParams{
				Status: string(result.Status), CompletedAt: &completedAt, MessageCount: result.MessageCount, SizeBytes: result.SizeBytes,
				DownloadUrl: nullString(result.DownloadURL), ExpiresAt: nullTime(result.ExpiresAt), FailureCode: nullString(result.FailureCode),
				OrgID: org, ID: requestID,
			})
		}
		applied = n > 0
		return err
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}
