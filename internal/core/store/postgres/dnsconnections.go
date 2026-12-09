//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func toDNSConnection(r *storedb.DnsProviderConnection) model.DNSConnection {
	return model.DNSConnection{
		ID: model.NewDNSConnectionID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID),
		DomainID: model.NewDomainID(model.UUID(r.DomainID)), Provider: r.Provider, Zone: r.ZoneName,
		CredentialsSealed: r.CredentialsEnc, Status: model.DNSConnectionStatus(r.Status),
		LastErrorCode: model.DNSProviderErrorCode(derefString(r.LastErrorCode)), LastAppliedAt: optionalTime(r.LastAppliedAt),
		CreatedAt: utc(r.CreatedAt), UpdatedAt: utc(r.UpdatedAt),
	}
}

// CreateDNSConnection implements ports.DNSConnectionStore. A domain missing
// from the tenant fails the composite foreign key and is reported as not
// found; a second connection of the domain violates its unique key.
func (v *view) CreateDNSConnection(ctx context.Context, orgID model.OrgID, connection model.DNSConnection) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckDNSConnection(orgID, &connection); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, connection.DomainID)
	if err != nil {
		return model.Invalid("domain_id", "malformed domain id")
	}
	id, err := fromModel(connection.ID.UUID())
	if err != nil {
		return model.Invalid("id", "malformed connection id")
	}
	return v.tenantCall(ctx, "create dns connection", orgID, true, func(q *storedb.Queries) error {
		return q.CreateDNSConnection(ctx, storedb.CreateDNSConnectionParams{
			ID: id, OrgID: org, DomainID: dom, Provider: connection.Provider, ZoneName: connection.Zone, CredentialsEnc: connection.CredentialsSealed,
			Status: string(connection.Status), LastErrorCode: nullString(string(connection.LastErrorCode)),
			LastAppliedAt: nullTime(connection.LastAppliedAt), CreatedAt: connection.CreatedAt,
		})
	})
}

// GetDNSConnection implements ports.DNSConnectionStore.
func (v *view) GetDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DNSConnection, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return model.DNSConnection{}, err
	}
	var row storedb.DnsProviderConnection
	err = v.tenantCall(ctx, "get dns connection", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetDNSConnection(ctx, storedb.GetDNSConnectionParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return model.DNSConnection{}, err
	}
	return toDNSConnection(&row), nil
}

// ListDNSConnections implements ports.DNSConnectionStore.
func (v *view) ListDNSConnections(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.DNSConnection], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.DNSConnection]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.DNSConnection]{}, err
	}
	var rows []storedb.DnsProviderConnection
	err = v.tenantCall(ctx, "list dns connections", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListDNSConnections(ctx, storedb.ListDNSConnectionsParams{
			OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.DNSConnection]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.DnsProviderConnection) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.DnsProviderConnection) model.DNSConnection { return toDNSConnection(&r) }), nil
}

// UpdateDNSConnectionState implements ports.DNSConnectionStore.
func (v *view) UpdateDNSConnectionState(ctx context.Context, orgID model.OrgID, id model.DNSConnectionID, state model.DNSConnectionState) (model.DNSConnection, error) {
	if err := model.CheckDNSConnectionState(state); err != nil {
		return model.DNSConnection{}, err
	}
	org, err := orgParam(orgID)
	if err != nil {
		return model.DNSConnection{}, err
	}
	conn, err := fromModel(id.UUID())
	if err != nil {
		return model.DNSConnection{}, notFound("dns connection")
	}
	var row storedb.DnsProviderConnection
	err = v.tenantCall(ctx, "update dns connection", orgID, true, func(q *storedb.Queries) error {
		row, err = q.UpdateDNSConnectionState(ctx, storedb.UpdateDNSConnectionStateParams{
			OrgID: org, ID: conn, Status: string(state.Status), LastErrorCode: nullString(string(state.LastErrorCode)),
			AppliedAt: nullTime(state.AppliedAt), UpdatedAt: state.At,
		})
		return err
	})
	if err != nil {
		return model.DNSConnection{}, err
	}
	return toDNSConnection(&row), nil
}

// DeleteDNSConnection implements ports.DNSConnectionStore.
func (v *view) DeleteDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) error {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete dns connection", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteDNSConnection(ctx, storedb.DeleteDNSConnectionParams{OrgID: org, DomainID: dom})
		if err == nil && n == 0 {
			return notFound("dns connection")
		}
		return err
	})
}

// AcquireDNSApplyLease implements ports.DNSConnectionStore. A domain
// missing from the tenant fails the composite foreign key (not found); a
// live lease of another holder leaves the upsert without a row.
func (v *view) AcquireDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string,
	now time.Time, ttl time.Duration,
) error {
	if err := model.CheckDNSApplyLease(holder, ttl); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "acquire dns apply lease", orgID, true, func(q *storedb.Queries) error {
		n, err := q.AcquireDNSApplyLease(ctx, storedb.AcquireDNSApplyLeaseParams{
			OrgID: org, DomainID: dom, Holder: holder, ExpiresAt: now.Add(ttl), Now: now,
		})
		if err == nil && n == 0 {
			return fmt.Errorf("dns apply lease of the domain is held: %w", model.ErrConflict)
		}
		return err
	})
}

// ReleaseDNSApplyLease implements ports.DNSConnectionStore.
func (v *view) ReleaseDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string) error {
	org, err := orgParam(orgID)
	if err != nil {
		return err
	}
	dom, err := fromModel(domainID.UUID())
	if err != nil {
		return nil //nolint:nilerr // a malformed domain id holds no lease
	}
	return v.tenantCall(ctx, "release dns apply lease", orgID, true, func(q *storedb.Queries) error {
		return q.ReleaseDNSApplyLease(ctx, storedb.ReleaseDNSApplyLeaseParams{OrgID: org, DomainID: dom, Holder: holder})
	})
}
