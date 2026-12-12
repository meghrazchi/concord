//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Invalid errors are validation errors.
package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func toCertificate(r *storedb.DomainCertificate) model.Certificate {
	return model.Certificate{
		OrgID: toOrgID(r.OrgID), DomainID: model.NewDomainID(model.UUID(r.DomainID)), Host: r.Host,
		Purpose: model.CertificatePurpose(r.Purpose), ChainPEM: derefString(r.ChainPem), KeySealed: r.KeyEnc,
		NotBefore: optionalTime(r.NotBefore), NotAfter: optionalTime(r.NotAfter), IssuedAt: optionalTime(r.IssuedAt),
		LeaseID: derefString(r.LeaseID), LeaseUntil: optionalTime(r.LeaseUntil), Failures: int(r.Failures),
		NextAttemptAt: optionalTime(r.NextAttemptAt), LastFailure: derefString(r.LastFailure), CreatedAt: utc(r.CreatedAt),
	}
}

// WantCertificate implements ports.CertificateStore. A domain missing from
// the tenant fails the composite foreign key (not found); a host that
// already exists is fine for the same domain and a conflict for any other.
func (v *view) WantCertificate(ctx context.Context, orgID model.OrgID, domainID model.DomainID, host string, purpose model.CertificatePurpose, createdAt time.Time) error {
	if host == "" || !purpose.Valid() {
		return model.Invalid("host", "a host and a known purpose are required")
	}
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "want certificate", orgID, true, func(queries *storedb.Queries) error {
		// Check the domain first: ON CONFLICT (host) is decided before the
		// composite foreign key, so without this a host held by another
		// tenant would answer "conflict" and reveal that it exists.
		exists, err := queries.DomainExists(ctx, storedb.DomainExistsParams{OrgID: org, ID: dom})
		if err != nil {
			return err
		}
		if !exists {
			return notFound("domain")
		}
		n, err := queries.WantCertificate(ctx, storedb.WantCertificateParams{
			Host: host, OrgID: org, DomainID: dom, Purpose: string(purpose), CreatedAt: createdAt,
		})
		if err != nil || n == 1 {
			return err
		}
		existing, err := queries.GetCertificate(ctx, storedb.GetCertificateParams{OrgID: org, Host: host})
		if err != nil || existing.DomainID != dom {
			// Another organization's row is invisible here: a conflict too.
			return conflict("certificate host")
		}
		return nil
	})
}

// GetCertificate implements ports.CertificateStore.
func (v *view) GetCertificate(ctx context.Context, orgID model.OrgID, host string) (model.Certificate, error) {
	org, err := orgUUID(orgID)
	if err != nil {
		return model.Certificate{}, err
	}
	var row storedb.DomainCertificate
	err = v.tenantCall(ctx, "get certificate", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetCertificate(ctx, storedb.GetCertificateParams{OrgID: org, Host: host})
		return err
	})
	if err != nil {
		return model.Certificate{}, err
	}
	return toCertificate(&row), nil
}

// ListCertificates implements ports.CertificateStore.
func (v *view) ListCertificates(ctx context.Context, orgID model.OrgID, domainID model.DomainID) ([]model.Certificate, error) {
	org, dom, err := domainKey(orgID, domainID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.DomainCertificate
	err = v.tenantCall(ctx, "list certificates", orgID, false, func(q *storedb.Queries) error {
		var exists bool
		if exists, err = q.DomainExists(ctx, storedb.DomainExistsParams{OrgID: org, ID: dom}); err != nil {
			return err
		}
		if !exists {
			return notFound("domain")
		}
		rows, err = q.ListCertificates(ctx, storedb.ListCertificatesParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Certificate, len(rows))
	for i := range rows {
		out[i] = toCertificate(&rows[i])
	}
	return out, nil
}

// LeaseCertificate implements ports.CertificateStore. A host that exists
// but is leased leaves the update without a row: a conflict, unless the host
// is not there at all.
func (v *view) LeaseCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, now, until time.Time) error {
	if leaseID == "" || !until.After(now) {
		return model.Invalid("lease", "a lease needs an ID and an end after now")
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "lease certificate", orgID, true, func(q *storedb.Queries) error {
		n, err := q.LeaseCertificate(ctx, storedb.LeaseCertificateParams{
			LeaseID: &leaseID, LeaseUntil: &until, OrgID: org, Host: host, Now: now,
		})
		if err != nil || n == 1 {
			return err
		}
		return v.missingOrConflict(ctx, q, org, host)
	})
}

// missingOrConflict says why an update that needed a lease changed no row.
func (v *view) missingOrConflict(ctx context.Context, q *storedb.Queries, org uuid.UUID, host string) error {
	exists, err := q.CertificateExists(ctx, storedb.CertificateExistsParams{OrgID: org, Host: host})
	if err != nil {
		return err
	}
	if !exists {
		return notFound("certificate")
	}
	return conflict("certificate lease")
}

// SaveCertificate implements ports.CertificateStore.
func (v *view) SaveCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, issued model.IssuedCertificate) error {
	if issued.ChainPEM == "" || len(issued.KeySealed) == 0 || !issued.NotAfter.After(issued.NotBefore) {
		return model.Invalid("certificate", "a chain, a sealed key and a validity are required")
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "save certificate", orgID, true, func(q *storedb.Queries) error {
		n, err := q.SaveCertificate(ctx, storedb.SaveCertificateParams{
			ChainPem: &issued.ChainPEM, KeyEnc: issued.KeySealed, NotBefore: &issued.NotBefore, NotAfter: &issued.NotAfter,
			IssuedAt: &issued.At, OrgID: org, Host: host, LeaseID: &leaseID, Now: issued.At,
		})
		if err != nil || n == 1 {
			return err
		}
		return v.missingOrConflict(ctx, q, org, host)
	})
}

// FailCertificate implements ports.CertificateStore.
func (v *view) FailCertificate(ctx context.Context, orgID model.OrgID, host, leaseID string, failure model.CertificateFailureRecord) error {
	if !failure.Failure.Valid() {
		return model.Invalid("failure", "unknown failure class")
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	class := string(failure.Failure)
	return v.tenantCall(ctx, "fail certificate", orgID, true, func(q *storedb.Queries) error {
		n, err := q.FailCertificate(ctx, storedb.FailCertificateParams{
			LastFailure: &class, NextAttemptAt: &failure.NextAttemptAt, OrgID: org, Host: host, LeaseID: &leaseID,
		})
		if err != nil || n == 1 {
			return err
		}
		return v.missingOrConflict(ctx, q, org, host)
	})
}

// DeleteCertificate implements ports.CertificateStore.
func (v *view) DeleteCertificate(ctx context.Context, orgID model.OrgID, host string) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete certificate", orgID, true, func(q *storedb.Queries) error {
		return q.DeleteCertificate(ctx, storedb.DeleteCertificateParams{OrgID: org, Host: host})
	})
}

// ListCertificateWork implements ports.CertificateStore through the
// SECURITY DEFINER concord_certificate_work.
func (v *view) ListCertificateWork(ctx context.Context, now, renewBefore time.Time, limit int) ([]model.CertificateWork, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	var rows []storedb.ListCertificateWorkRow
	err := v.platformCall(ctx, "list certificate work", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListCertificateWork(ctx, storedb.ListCertificateWorkParams{Now: now, RenewBefore: renewBefore, RowLimit: int64(limit)})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.CertificateWork, len(rows))
	for i := range rows {
		out[i] = model.CertificateWork{OrgID: toOrgID(rows[i].OrgID), Host: rows[i].Host, NotAfter: optionalTime(rows[i].NotAfter)}
	}
	return out, nil
}
