//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// maxActiveAppPasswordRows bounds ListActiveAppPasswords: 1000 mailboxes
// of at most model.MaxAppPasswordsPerMailbox each.
const maxActiveAppPasswordRows = 1000 * model.MaxAppPasswordsPerMailbox

func toAppPassword(r *storedb.AppPassword) model.AppPassword {
	return model.AppPassword{
		ID: model.NewAppPasswordID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), MailboxID: model.NewMailboxID(model.UUID(r.MailboxID)),
		Label: r.Label, KeyID: r.KeyID, SecretHash: r.SecretHash, CreatedAt: utc(r.CreatedAt),
		LastUsedAt: optionalTime(r.LastUsedAt), RevokedAt: optionalTime(r.RevokedAt),
	}
}

// appPasswordKey parses the keys of an app password call; a malformed
// mailbox or app password ID is not found.
func appPasswordKey(orgID model.OrgID, mailboxID model.MailboxID) (org, mbx uuid.UUID, err error) {
	if org, err = orgUUID(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if mbx, err = fromModel(mailboxID.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("mailbox")
	}
	return org, mbx, nil
}

// CreateAppPassword implements ports.InboxStore. The insert selects the
// mailbox of the tenant, so another tenant's mailbox yields no row.
func (v *view) CreateAppPassword(ctx context.Context, orgID model.OrgID, apw model.AppPassword) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckAppPassword(orgID, &apw); err != nil {
		return err
	}
	org, mbx, err := appPasswordKey(orgID, apw.MailboxID)
	if err != nil {
		return err
	}
	id, err := fromModel(apw.ID.UUID())
	if err != nil {
		return model.Invalid("id", "malformed app password id")
	}
	return v.tenantCall(ctx, "create app password", orgID, true, func(q *storedb.Queries) error {
		n, err := q.CreateAppPassword(ctx, storedb.CreateAppPasswordParams{
			ID: id, Label: apw.Label, KeyID: apw.KeyID, SecretHash: apw.SecretHash, CreatedAt: apw.CreatedAt, OrgID: org, MailboxID: mbx,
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

// GetAppPassword implements ports.InboxStore.
func (v *view) GetAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID) (model.AppPassword, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.AppPassword{}, err
	}
	apw, err := fromModel(id.UUID())
	if err != nil {
		return model.AppPassword{}, notFound("app password")
	}
	var row storedb.AppPassword
	err = v.tenantCall(ctx, "get app password", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetAppPassword(ctx, storedb.GetAppPasswordParams{OrgID: org, MailboxID: mbx, ID: apw})
		return err
	})
	if err != nil {
		return model.AppPassword{}, err
	}
	return toAppPassword(&row), nil
}

// GetAppPasswordByKeyID implements ports.InboxStore.
func (v *view) GetAppPasswordByKeyID(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, keyID string) (model.AppPassword, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.AppPassword{}, err
	}
	var row storedb.AppPassword
	err = v.tenantCall(ctx, "get app password by key id", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetAppPasswordByKeyID(ctx, storedb.GetAppPasswordByKeyIDParams{OrgID: org, MailboxID: mbx, KeyID: keyID})
		return err
	})
	if err != nil {
		return model.AppPassword{}, err
	}
	return toAppPassword(&row), nil
}

// ListAppPasswords implements ports.InboxStore.
func (v *view) ListAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, page model.PageRequest) (model.Page[model.AppPassword], error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	var rows []storedb.AppPassword
	err = v.tenantCall(ctx, "list app passwords", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListAppPasswords(ctx, storedb.ListAppPasswordsParams{
			OrgID: org, MailboxID: mbx, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.AppPassword) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.AppPassword) model.AppPassword { return toAppPassword(&r) }), nil
}

// LockMailboxAppPasswords implements ports.InboxStore.
func (v *view) LockMailboxAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) error {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "lock mailbox for app passwords", orgID, true, func(q *storedb.Queries) error {
		_, err := q.LockMailboxForAppPasswords(ctx, storedb.LockMailboxForAppPasswordsParams{OrgID: org, MailboxID: mbx})
		return err
	})
}

// CountActiveAppPasswords implements ports.InboxStore.
func (v *view) CountActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID) (int, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count app passwords", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountActiveAppPasswords(ctx, storedb.CountActiveAppPasswordsParams{OrgID: org, MailboxID: mbx})
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// RevokeAppPassword implements ports.InboxStore.
func (v *view) RevokeAppPassword(ctx context.Context, orgID model.OrgID, mailboxID model.MailboxID, id model.AppPasswordID, revokedAt time.Time) (model.AppPassword, error) {
	org, mbx, err := appPasswordKey(orgID, mailboxID)
	if err != nil {
		return model.AppPassword{}, err
	}
	apw, err := fromModel(id.UUID())
	if err != nil {
		return model.AppPassword{}, notFound("app password")
	}
	if revokedAt.IsZero() {
		return model.AppPassword{}, model.Invalid("revoked_at", "must be set")
	}
	var row storedb.AppPassword
	err = v.tenantCall(ctx, "revoke app password", orgID, true, func(q *storedb.Queries) error {
		row, err = q.RevokeAppPassword(ctx, storedb.RevokeAppPasswordParams{RevokedAt: &revokedAt, OrgID: org, MailboxID: mbx, ID: apw})
		return err
	})
	if err != nil {
		return model.AppPassword{}, err
	}
	return toAppPassword(&row), nil
}

// TouchAppPassword implements ports.InboxStore.
func (v *view) TouchAppPassword(ctx context.Context, orgID model.OrgID, id model.AppPasswordID, usedAt time.Time) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	apw, err := fromModel(id.UUID())
	if err != nil {
		return notFound("app password")
	}
	return v.tenantCall(ctx, "touch app password", orgID, true, func(q *storedb.Queries) error {
		n, err := q.TouchAppPassword(ctx, storedb.TouchAppPasswordParams{UsedAt: &usedAt, OrgID: org, ID: apw})
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("app password")
		}
		return nil
	})
}

// ListActiveAppPasswords implements ports.InboxStore.
func (v *view) ListActiveAppPasswords(ctx context.Context, orgID model.OrgID, mailboxIDs []model.MailboxID) (map[model.MailboxID][]model.AppPassword, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(mailboxIDs))
	for _, id := range mailboxIDs {
		mbx, err := fromModel(id.UUID())
		if err != nil {
			continue // a malformed ID has no app passwords
		}
		ids = append(ids, mbx)
	}
	var rows []storedb.AppPassword
	err = v.tenantCall(ctx, "list active app passwords", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListActiveAppPasswords(ctx, storedb.ListActiveAppPasswordsParams{OrgID: org, MailboxIds: ids, RowLimit: maxActiveAppPasswordRows})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[model.MailboxID][]model.AppPassword{}
	for i := range rows {
		a := toAppPassword(&rows[i])
		out[a.MailboxID] = append(out[a.MailboxID], a)
	}
	return out, nil
}
