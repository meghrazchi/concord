//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// revokeBatchSize bounds one revocation statement; the store repeats it until
// a batch comes back short.
const revokeBatchSize = 500

// RevokeDomainCredentials implements ports.CredentialStore.
func (v *view) RevokeDomainCredentials(ctx context.Context, orgID model.OrgID, domainID model.DomainID, revokedAt time.Time) ([]model.CredentialID, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return nil, err
	}
	if err := requireTime("revoked_at", revokedAt); err != nil {
		return nil, err
	}
	var rows []uuid.UUID
	err = v.tenantCall(ctx, "revoke domain credentials", orgID, true, func(q *storedb.Queries) error {
		for {
			batch, err := q.RevokeDomainCredentials(ctx, storedb.RevokeDomainCredentialsParams{
				RevokedAt: revokedAt, OrgID: org, DomainID: &dom, RowLimit: revokeBatchSize,
			})
			if err != nil {
				return err
			}
			rows = append(rows, batch...)
			if len(batch) < revokeBatchSize {
				return nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	revoked := make([]model.CredentialID, len(rows))
	for i, row := range rows {
		revoked[i] = model.NewCredentialID(model.UUID(row))
	}
	return revoked, nil
}

// DeleteDomain implements ports.DomainStore: one DELETE, whose foreign keys
// cascade to the rows that hang off the domain.
func (v *view) DeleteDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) error {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete domain", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteDomain(ctx, storedb.DeleteDomainParams{OrgID: org, ID: dom})
		if err == nil && n == 0 {
			return notFound("domain")
		}
		return err
	})
}

// CountDomainInboxObjects implements ports.InboxStore.
func (v *view) CountDomainInboxObjects(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DomainInboxCounts, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.DomainInboxCounts{}, err
	}
	var counts model.DomainInboxCounts
	err = v.tenantCall(ctx, "count domain inbox objects", orgID, false, func(q *storedb.Queries) error {
		mailboxes, err := q.CountDomainMailboxes(ctx, storedb.CountDomainMailboxesParams{OrgID: org, DomainID: dom})
		if err != nil {
			return err
		}
		aliases, err := q.CountDomainAliases(ctx, storedb.CountDomainAliasesParams{OrgID: org, DomainID: dom})
		if err != nil {
			return err
		}
		routes, err := q.CountInboundRoutes(ctx, storedb.CountInboundRoutesParams{OrgID: org, DomainID: dom})
		if err != nil {
			return err
		}
		counts = model.DomainInboxCounts{Mailboxes: int(mailboxes), Aliases: int(aliases), Routes: int(routes)}
		return nil
	})
	return counts, err
}
