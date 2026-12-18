//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// maxUnverifiedPage and maxExpirePage bound one release or expiry batch.
const (
	maxUnverifiedPage = 1000
	maxExpirePage     = 1000
)

// SetOwnershipMissingSince implements ports.DomainStore.
func (v *view) SetOwnershipMissingSince(ctx context.Context, orgID model.OrgID, id model.DomainID, since time.Time) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "set ownership missing since", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetOwnershipMissingSince(ctx, storedb.SetOwnershipMissingSinceParams{MissingSince: nullTime(since), OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// PauseDomain implements ports.DomainStore.
func (v *view) PauseDomain(ctx context.Context, orgID model.OrgID, id model.DomainID, reason string) (model.Domain, error) {
	if reason == "" || len(reason) > 32 {
		return model.Domain{}, model.Invalid("reason", "is required and at most 32 bytes")
	}
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "pause domain", orgID, true, func(q *storedb.Queries) error {
		row, err = q.PauseDomain(ctx, storedb.PauseDomainParams{PausedReason: reason, OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// ListUnverifiedDomains implements ports.DomainStore through the SECURITY
// DEFINER concord_unverified_domains.
func (v *view) ListUnverifiedDomains(ctx context.Context, cutoff time.Time, limit int) ([]model.DomainRef, error) {
	if err := requireTime("cutoff", cutoff); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	var rows []storedb.ListUnverifiedDomainsRow
	err := v.platformCall(ctx, "list unverified domains", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListUnverifiedDomains(ctx, storedb.ListUnverifiedDomainsParams{Cutoff: cutoff, RowLimit: int64(min(limit, maxUnverifiedPage))})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DomainRef, len(rows))
	for i := range rows {
		out[i] = model.DomainRef{OrgID: toOrgID(rows[i].OrgID), DomainID: model.NewDomainID(model.UUID(rows[i].ID))}
	}
	return out, nil
}

func toDomainClaim(row *storedb.DomainClaim) model.DomainClaim {
	return model.DomainClaim{
		ID: model.NewDomainID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Name: row.Name, Token: row.Token,
		CreatedAt: utc(row.CreatedAt), ExpiresAt: utc(row.ExpiresAt),
	}
}

// CreateDomainClaim implements ports.DomainStore.
func (v *view) CreateDomainClaim(ctx context.Context, orgID model.OrgID, claim model.DomainClaim) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if orgID == "" || claim.OrgID != orgID {
		return model.Invalid("claim", "org_id must match the tenant")
	}
	if err := claim.Validate(); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, claim.ID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create domain claim", orgID, true, func(q *storedb.Queries) error {
		return q.CreateDomainClaim(ctx, storedb.CreateDomainClaimParams{
			ID: dom, OrgID: org, Name: claim.Name, Token: claim.Token, CreatedAt: claim.CreatedAt, ExpiresAt: claim.ExpiresAt,
		})
	})
}

// GetDomainClaim implements ports.DomainStore.
func (v *view) GetDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.DomainClaim, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.DomainClaim{}, err
	}
	var row storedb.DomainClaim
	err = v.tenantCall(ctx, "get domain claim", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetDomainClaim(ctx, storedb.GetDomainClaimParams{OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.DomainClaim{}, err
	}
	return toDomainClaim(&row), nil
}

// GetDomainClaimByName implements ports.DomainStore.
func (v *view) GetDomainClaimByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainClaim, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.DomainClaim{}, err
	}
	var row storedb.DomainClaim
	err = v.tenantCall(ctx, "get domain claim by name", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetDomainClaimByName(ctx, storedb.GetDomainClaimByNameParams{OrgID: org, Name: name})
		return err
	})
	if err != nil {
		return model.DomainClaim{}, err
	}
	return toDomainClaim(&row), nil
}

// DeleteDomainClaim implements ports.DomainStore.
func (v *view) DeleteDomainClaim(ctx context.Context, orgID model.OrgID, id model.DomainID) error {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete domain claim", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteDomainClaim(ctx, storedb.DeleteDomainClaimParams{OrgID: org, ID: dom})
		if err == nil && n == 0 {
			return notFound("domain claim")
		}
		return err
	})
}

// ExpireDomainClaims implements ports.DomainStore through the SECURITY
// DEFINER concord_expire_domain_claims.
func (v *view) ExpireDomainClaims(ctx context.Context, now time.Time, limit int) (int, error) {
	if err := requireTime("now", now); err != nil {
		return 0, err
	}
	if limit <= 0 {
		return 0, model.Invalid("limit", "must be positive")
	}
	var expired int64
	err := v.platformCall(ctx, "expire domain claims", true, func(q *storedb.Queries) error {
		var err error
		expired, err = q.ExpireDomainClaims(ctx, storedb.ExpireDomainClaimsParams{Now: now, RowLimit: int64(min(limit, maxExpirePage))})
		return err
	})
	return int(expired), err
}

func toDomainDispute(row *storedb.DomainDispute) model.DomainDispute {
	return model.DomainDispute{
		ID: model.NewDisputeID(model.UUID(row.ID)), OrgID: toOrgID(row.OrgID), Name: row.Name, Contact: row.Contact,
		Token: row.Token, Status: model.DisputeStatus(row.Status), CreatedAt: utc(row.CreatedAt),
		ResolvedAt: optionalTime(row.ResolvedAt), ResolvedBy: row.ResolvedBy, Reason: row.ResolutionReason, Ticket: row.ResolutionTicket,
	}
}

func disputeKey(orgID model.OrgID, id model.DisputeID) (org, dispute uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if dispute, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("domain dispute")
	}
	return org, dispute, nil
}

// CreateDomainDispute implements ports.DomainDisputeStore.
func (v *view) CreateDomainDispute(ctx context.Context, orgID model.OrgID, dispute model.DomainDispute) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if orgID == "" || dispute.OrgID != orgID {
		return model.Invalid("dispute", "org_id must match the tenant")
	}
	if err := dispute.Validate(); err != nil {
		return err
	}
	org, id, err := disputeKey(orgID, dispute.ID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create domain dispute", orgID, true, func(q *storedb.Queries) error {
		return q.CreateDomainDispute(ctx, storedb.CreateDomainDisputeParams{
			ID: id, OrgID: org, Name: dispute.Name, Contact: dispute.Contact, Token: dispute.Token, CreatedAt: dispute.CreatedAt,
		})
	})
}

// GetOpenDomainDisputeByName implements ports.DomainDisputeStore.
func (v *view) GetOpenDomainDisputeByName(ctx context.Context, orgID model.OrgID, name string) (model.DomainDispute, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.DomainDispute{}, err
	}
	var row storedb.DomainDispute
	err = v.tenantCall(ctx, "get open domain dispute", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetOpenDomainDisputeByName(ctx, storedb.GetOpenDomainDisputeByNameParams{OrgID: org, Name: name})
		return err
	})
	if err != nil {
		return model.DomainDispute{}, err
	}
	return toDomainDispute(&row), nil
}

// CountOpenDomainDisputes implements ports.DomainDisputeStore.
func (v *view) CountOpenDomainDisputes(ctx context.Context, orgID model.OrgID) (int, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count open domain disputes", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountOpenDomainDisputes(ctx, org)
		return err
	})
	return int(n), err
}

// ResolveDomainDispute implements ports.DomainDisputeStore.
func (v *view) ResolveDomainDispute(ctx context.Context, orgID model.OrgID, id model.DisputeID, resolution model.DisputeResolution) (model.DomainDispute, error) {
	if err := resolution.Validate(); err != nil {
		return model.DomainDispute{}, err
	}
	org, dispute, err := disputeKey(orgID, id)
	if err != nil {
		return model.DomainDispute{}, err
	}
	var row storedb.DomainDispute
	err = v.tenantCall(ctx, "resolve domain dispute", orgID, true, func(q *storedb.Queries) error {
		row, err = q.ResolveDomainDispute(ctx, storedb.ResolveDomainDisputeParams{
			Status: string(resolution.Decision.Status()), ResolvedAt: resolution.ResolvedAt, ResolvedBy: resolution.ResolvedBy,
			Reason: resolution.Reason, Ticket: resolution.Ticket, OrgID: org, ID: dispute,
		})
		return err
	})
	if err != nil {
		return model.DomainDispute{}, err
	}
	return toDomainDispute(&row), nil
}

// GetDomainDispute implements ports.DomainDisputeStore through the SECURITY
// DEFINER concord_get_domain_dispute.
func (v *view) GetDomainDispute(ctx context.Context, id model.DisputeID) (model.DomainDispute, error) {
	dispute, err := fromModel(id.UUID())
	if err != nil {
		return model.DomainDispute{}, notFound("domain dispute")
	}
	var row storedb.DomainDispute
	err = v.platformCall(ctx, "get domain dispute", false, func(q *storedb.Queries) error {
		row, err = q.GetDomainDispute(ctx, dispute)
		return err
	})
	if err != nil {
		return model.DomainDispute{}, err
	}
	return toDomainDispute(&row), nil
}

// ListDomainDisputes implements ports.DomainDisputeStore through the
// SECURITY DEFINER concord_list_domain_disputes.
func (v *view) ListDomainDisputes(ctx context.Context, query model.DomainDisputeQuery) ([]model.DomainDispute, error) {
	if err := query.Validate(); err != nil {
		return nil, err
	}
	afterID, afterCreated := uuid.Nil, time.Unix(0, 0).UTC()
	if query.After != "" {
		var err error
		if afterID, err = fromModel(query.After.UUID()); err != nil {
			return nil, model.Invalid("after", "must be a dispute ID")
		}
		afterCreated = query.AfterCreatedAt
	}
	var rows []storedb.DomainDispute
	err := v.platformCall(ctx, "list domain disputes", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListDomainDisputes(ctx, storedb.ListDomainDisputesParams{
			Status: string(query.Status), AfterCreated: afterCreated, AfterID: afterID, RowLimit: int64(query.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DomainDispute, len(rows))
	for i := range rows {
		out[i] = toDomainDispute(&rows[i])
	}
	return out, nil
}
