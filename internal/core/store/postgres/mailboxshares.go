//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// maxSharesOfMailboxesRows bounds ListSharesOfMailboxes: 1000 mailboxes of
// at most model.MaxSharesPerMailbox grants each.
const maxSharesOfMailboxesRows = 1000 * model.MaxSharesPerMailbox

func toMailboxShare(r *storedb.MailboxShare) model.MailboxShare {
	return model.MailboxShare{
		OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.DomainID)),
		MailboxID: model.NewMailboxID(model.UUID(r.MailboxID)), GranteeMailboxID: model.NewMailboxID(model.UUID(r.GranteeMailboxID)),
		Rights: model.ShareRights(r.Rights), CreatedAt: utc(r.CreatedAt),
	}
}

func toMailboxShares(rows []storedb.MailboxShare) []model.MailboxShare {
	out := make([]model.MailboxShare, len(rows))
	for i := range rows {
		out[i] = toMailboxShare(&rows[i])
	}
	return out
}

// shareKey parses the mailbox IDs of a share call; a malformed ID is not
// found.
func shareKey(orgID model.OrgID, mailboxID, granteeID model.MailboxID) (org, mbx, grantee uuid.UUID, err error) {
	if org, mbx, err = appPasswordKey(orgID, mailboxID); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, err
	}
	if grantee, err = fromModel(granteeID.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, uuid.Nil, notFound("mailbox")
	}
	return org, mbx, grantee, nil
}

// PutMailboxShare implements ports.InboxStore. The insert selects both
// mailboxes of the tenant and domain, so a foreign mailbox yields no row.
func (v *view) PutMailboxShare(ctx context.Context, orgID model.OrgID, share model.MailboxShare) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckMailboxShare(orgID, &share); err != nil {
		return err
	}
	org, mbx, grantee, err := shareKey(orgID, share.MailboxID, share.GranteeMailboxID)
	if err != nil {
		return err
	}
	_, dom, err := domainKey(orgID, share.DomainID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "put mailbox share", orgID, true, func(q *storedb.Queries) error {
		n, err := q.PutMailboxShare(ctx, storedb.PutMailboxShareParams{
			Rights: string(share.Rights), CreatedAt: share.CreatedAt, OrgID: org, DomainID: dom, MailboxID: mbx, GranteeMailboxID: grantee,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("mailbox")
		}
		return nil
	})
}

// DeleteMailboxShare implements ports.InboxStore.
func (v *view) DeleteMailboxShare(ctx context.Context, orgID model.OrgID, mailboxID, granteeID model.MailboxID) error {
	org, mbx, grantee, err := shareKey(orgID, mailboxID, granteeID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete mailbox share", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteMailboxShare(ctx, storedb.DeleteMailboxShareParams{OrgID: org, MailboxID: mbx, GranteeMailboxID: grantee})
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("share")
		}
		return nil
	})
}

// ListMailboxShares implements ports.InboxStore.
func (v *view) ListMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) ([]model.MailboxShare, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.MailboxShare
	err = v.tenantCall(ctx, "list mailbox shares", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListMailboxShares(ctx, storedb.ListMailboxSharesParams{OrgID: org, MailboxID: mbx, RowLimit: model.MaxSharesPerMailbox})
		return err
	})
	if err != nil {
		return nil, err
	}
	return toMailboxShares(rows), nil
}

// ListSharesGrantedTo implements ports.InboxStore.
func (v *view) ListSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) ([]model.MailboxShare, error) {
	org, grantee, err := appPasswordKey(orgID, granteeID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.MailboxShare
	err = v.tenantCall(ctx, "list shares granted to", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListSharesGrantedTo(ctx, storedb.ListSharesGrantedToParams{OrgID: org, GranteeMailboxID: grantee, RowLimit: model.MaxSharesPerGrantee})
		return err
	})
	if err != nil {
		return nil, err
	}
	return toMailboxShares(rows), nil
}

// ListSharesOfMailboxes implements ports.InboxStore.
func (v *view) ListSharesOfMailboxes(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.MailboxShare, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(mailboxIDs))
	for _, id := range mailboxIDs {
		mbx, err := fromModel(id.UUID())
		if err != nil {
			continue // a malformed ID has no shares
		}
		ids = append(ids, mbx)
	}
	var rows []storedb.MailboxShare
	err = v.tenantCall(ctx, "list shares of mailboxes", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListSharesOfMailboxes(ctx, storedb.ListSharesOfMailboxesParams{OrgID: org, MailboxIds: ids, RowLimit: maxSharesOfMailboxesRows})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[model.MailboxID][]model.MailboxShare{}
	for i := range rows {
		share := toMailboxShare(&rows[i])
		out[share.MailboxID] = append(out[share.MailboxID], share)
	}
	return out, nil
}

// LockMailboxShares implements ports.InboxStore.
func (v *view) LockMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error {
	return v.LockMailboxAppPasswords(ctx, orgID, mailboxID)
}

// CountMailboxShares implements ports.InboxStore.
func (v *view) CountMailboxShares(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count mailbox shares", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountMailboxShares(ctx, storedb.CountMailboxSharesParams{OrgID: org, MailboxID: mbx})
		return err
	})
	return int(n), err
}

// CountSharesGrantedTo implements ports.InboxStore.
func (v *view) CountSharesGrantedTo(ctx context.Context, orgID model.OrgID, granteeID model.MailboxID) (int, error) {
	org, grantee, err := appPasswordKey(orgID, granteeID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count shares granted to", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountSharesGrantedTo(ctx, storedb.CountSharesGrantedToParams{OrgID: org, GranteeMailboxID: grantee})
		return err
	})
	return int(n), err
}
