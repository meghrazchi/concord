//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func toDomain(row *storedb.Domain) model.Domain {
	return model.Domain{
		ID:           model.NewDomainID(model.UUID(row.ID)),
		OrgID:        toOrgID(row.OrgID),
		Name:         row.Name,
		Status:       model.DomainStatus(row.Status),
		VerifyToken:  row.VerifyToken,
		DKIMSelector: row.DkimSelector,
		DKIMMode:     model.DKIMMode(row.DkimMode),

		TrackingEnabled: row.TrackingEnabled, TrackingCertificateReady: row.TrackingCertificateReady,
		BIMILogoURL: row.BimiLogoUrl, BIMICertificateURL: row.BimiCertificateUrl,
		CreatedAt:     utc(row.CreatedAt),
		VerifiedAt:    optionalTime(row.VerifiedAt),
		NextCheckAt:   optionalTime(row.NextCheckAt),
		LastCheckedAt: optionalTime(row.LastCheckedAt),
		CheckFailures: int(row.CheckFailures),

		OwnershipInherited: row.OwnershipInherited, OwnershipMissingSince: optionalTime(row.OwnershipMissingSince),
		PausedReason: row.PausedReason,
	}
}

// domainKey parses the tenant and domain ID of a lookup; a malformed domain
// ID can match nothing.
func domainKey(orgID model.OrgID, id model.DomainID) (org, dom uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if dom, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("domain")
	}
	return org, dom, nil
}

// CreateDomain implements ports.DomainStore.
func (v *view) CreateDomain(ctx context.Context, orgID model.OrgID, domain model.Domain) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if domain.ID == "" || domain.Name == "" || orgID == "" || domain.OrgID != orgID {
		return model.Invalid("domain", "id and name are required and org_id must match the tenant")
	}
	if err := requireTime("created_at", domain.CreatedAt); err != nil {
		return err
	}
	status := domain.Status
	if status == "" {
		status = model.DomainPending
	}
	if !status.Valid() {
		return model.Invalid("status", "unknown domain status")
	}
	id, err := fromModel(domain.ID.UUID())
	if err != nil {
		return err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	mode := domain.DKIMMode.Effective()
	if !mode.Valid() {
		return model.Invalid("dkim_mode", "unknown DKIM mode")
	}
	return v.tenantCall(ctx, "create domain", orgID, true, func(q *storedb.Queries) error {
		return q.CreateDomain(ctx, storedb.CreateDomainParams{
			ID: id, OrgID: org, Name: domain.Name, Status: string(status), VerifyToken: domain.VerifyToken,
			DkimSelector: domain.DKIMSelector, DkimMode: string(mode), OwnershipInherited: domain.OwnershipInherited, CreatedAt: domain.CreatedAt,
		})
	})
}

// GetDomain implements ports.DomainStore.
func (v *view) GetDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "get domain", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetDomain(ctx, storedb.GetDomainParams{OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// LockDomain implements ports.DomainStore: SELECT ... FOR NO KEY UPDATE, so
// inside InTenantTx the row stays locked until the transaction ends.
func (v *view) LockDomain(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "lock domain", orgID, false, func(q *storedb.Queries) error {
		row, err = q.LockDomain(ctx, storedb.LockDomainParams{OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// GetDomainByName implements ports.DomainStore.
func (v *view) GetDomainByName(ctx context.Context, orgID model.OrgID, name string) (model.Domain, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "get domain by name", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetDomainByName(ctx, storedb.GetDomainByNameParams{OrgID: org, Name: name})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// LookupDomainByName implements ports.DomainStore through the SECURITY
// DEFINER concord_domain_by_name (the MTA-STS host of the edge).
func (v *view) LookupDomainByName(ctx context.Context, name string) (model.Domain, error) {
	if name == "" {
		return model.Domain{}, notFound("domain")
	}
	var row storedb.LookupDomainByNameRow
	err := v.platformCall(ctx, "lookup domain by name", false, func(q *storedb.Queries) error {
		var err error
		row, err = q.LookupDomainByName(ctx, name)
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&storedb.Domain{
		ID: row.ID, OrgID: row.OrgID, Name: row.Name, Status: row.Status, VerifyToken: row.VerifyToken,
		DkimSelector: row.DkimSelector, CreatedAt: row.CreatedAt, VerifiedAt: row.VerifiedAt,
		NextCheckAt: row.NextCheckAt, LastCheckedAt: row.LastCheckedAt, CheckFailures: row.CheckFailures,
	}), nil
}

// ListDomains implements ports.DomainStore.
func (v *view) ListDomains(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Domain], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Domain]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Domain]{}, err
	}
	var rows []storedb.Domain
	err = v.tenantCall(ctx, "list domains", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListDomains(ctx, storedb.ListDomainsParams{
			OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Domain]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.Domain) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Domain) model.Domain { return toDomain(&r) }), nil
}

// UpdateDomainStatus implements ports.DomainStore.
func (v *view) UpdateDomainStatus(ctx context.Context, orgID model.OrgID, id model.DomainID, status model.DomainStatus, changedAt time.Time) (model.Domain, error) {
	if !status.Valid() {
		return model.Domain{}, model.Invalid("status", "unknown domain status")
	}
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	if status == model.DomainActive {
		if err := requireTime("verified_at", changedAt); err != nil {
			return model.Domain{}, err
		}
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "update domain status", orgID, true, func(q *storedb.Queries) error {
		row, err = q.UpdateDomainStatus(ctx, storedb.UpdateDomainStatusParams{
			Status: string(status), ChangedAt: changedAt, OrgID: org, ID: dom,
		})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// SetDKIMMode implements ports.DomainStore.
func (v *view) SetDKIMMode(ctx context.Context, orgID model.OrgID, id model.DomainID, mode model.DKIMMode) (model.Domain, error) {
	if !mode.Valid() {
		return model.Domain{}, model.Invalid("dkim_mode", "unknown DKIM mode")
	}
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "set dkim mode", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetDomainDKIMMode(ctx, storedb.SetDomainDKIMModeParams{DkimMode: string(mode), OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// SetTrackingEnabled implements ports.DomainStore.
func (v *view) SetTrackingEnabled(ctx context.Context, orgID model.OrgID, id model.DomainID, enabled bool) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "set domain tracking", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetDomainTrackingEnabled(ctx, storedb.SetDomainTrackingEnabledParams{TrackingEnabled: enabled, OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// SetBIMI implements ports.DomainStore.
func (v *view) SetBIMI(ctx context.Context, orgID model.OrgID, id model.DomainID, logoURL, certificateURL string) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "set domain bimi", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetDomainBIMI(ctx, storedb.SetDomainBIMIParams{BimiLogoUrl: logoURL, BimiCertificateUrl: certificateURL, OrgID: org, ID: dom})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// SetTrackingCertificateReady implements ports.DomainStore.
func (v *view) SetTrackingCertificateReady(ctx context.Context, orgID model.OrgID, id model.DomainID, ready bool) (model.Domain, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return model.Domain{}, err
	}
	var row storedb.Domain
	err = v.tenantCall(ctx, "set domain tracking certificate", orgID, true, func(q *storedb.Queries) error {
		row, err = q.SetDomainTrackingCertificateReady(ctx, storedb.SetDomainTrackingCertificateReadyParams{
			TrackingCertificateReady: ready, OrgID: org, ID: dom,
		})
		return err
	})
	if err != nil {
		return model.Domain{}, err
	}
	return toDomain(&row), nil
}

// requireDomain reports ErrNotFound when the domain is not the tenant's.
func requireDomain(ctx context.Context, q *storedb.Queries, org, dom uuid.UUID) error {
	ok, err := q.DomainExists(ctx, storedb.DomainExistsParams{OrgID: org, ID: dom})
	if err != nil {
		return fmt.Errorf("domain exists: %w", err)
	}
	if !ok {
		return notFound("domain")
	}
	return nil
}

func validCheckStatus(s model.DNSCheckStatus) bool {
	switch s {
	case model.DNSCheckPending, model.DNSCheckVerified, model.DNSCheckMissing, model.DNSCheckMismatch, model.DNSCheckError:
		return true
	default:
		return false
	}
}

// maxDNSChecks bounds the records of one domain's plan.
const maxDNSChecks = 1000

// PutDNSChecks implements ports.DomainStore.
func (v *view) PutDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID, checks []model.DNSCheck) error {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return err
	}
	if len(checks) > maxDNSChecks {
		return model.Invalid("checks", "too many records")
	}
	params := make([]storedb.InsertDNSCheckParams, len(checks))
	for i := range checks {
		check := &checks[i]
		if !validCheckStatus(check.Status) {
			return model.Invalid("status", "unknown DNS check status")
		}
		observed := slices.Clone(check.Observed)
		if observed == nil {
			observed = []string{}
		}
		params[i] = storedb.InsertDNSCheckParams{
			OrgID: org, DomainID: dom, Position: int64(i),
			Purpose: string(check.Record.Purpose), RecordType: string(check.Record.Type), Name: check.Record.Name, Value: check.Record.Value,
			Priority: int64(check.Record.Priority), Ttl: int64(check.Record.TTL), Required: check.Record.Required,
			Status: string(check.Status), Observed: observed, Fix: check.Fix, CheckedAt: nullTime(check.CheckedAt),
		}
	}
	return v.tenantCall(ctx, "put dns checks", orgID, true, func(q *storedb.Queries) error {
		if err := requireDomain(ctx, q, org, dom); err != nil {
			return err
		}
		if err := q.DeleteDNSChecks(ctx, storedb.DeleteDNSChecksParams{OrgID: org, DomainID: dom}); err != nil {
			return fmt.Errorf("delete dns checks: %w", err)
		}
		return execBatch(q.InsertDNSCheck(ctx, params))
	})
}

// batchExec is the generated result of a :batchexec query.
type batchExec interface {
	Exec(f func(int, error))
	Close() error
}

// execBatch runs every statement of a batch and returns the first error.
func execBatch(b batchExec) error {
	var first error
	b.Exec(func(_ int, err error) {
		if err != nil && first == nil {
			first = err
		}
	})
	if err := b.Close(); err != nil && first == nil {
		first = err
	}
	if first != nil {
		return fmt.Errorf("batch: %w", first)
	}
	return nil
}

// ListDNSChecks implements ports.DomainStore.
func (v *view) ListDNSChecks(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DNSCheck, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return nil, err
	}
	var rows []storedb.ListDNSChecksRow
	err = v.tenantCall(ctx, "list dns checks", orgID, false, func(q *storedb.Queries) error {
		if err := requireDomain(ctx, q, org, dom); err != nil {
			return err
		}
		rows, err = q.ListDNSChecks(ctx, storedb.ListDNSChecksParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DNSCheck, len(rows))
	for i := range rows {
		row := &rows[i]
		var observed []string
		if len(row.Observed) > 0 {
			observed = row.Observed
		}
		out[i] = model.DNSCheck{
			Record: model.DNSRecord{
				Purpose: model.DNSRecordPurpose(row.Purpose), Type: model.DNSRecordType(row.RecordType),
				Name: row.Name, Value: row.Value,
				Priority: uint16(row.Priority), //nolint:gosec // G115: CHECK (priority BETWEEN 0 AND 65535)
				TTL:      uint32(row.Ttl),      //nolint:gosec // G115: CHECK (ttl BETWEEN 0 AND 4294967295)
				Required: row.Required,
			},
			Status: model.DNSCheckStatus(row.Status), Observed: observed, Fix: row.Fix, CheckedAt: optionalTime(row.CheckedAt),
		}
	}
	return out, nil
}

// PutDKIMKey implements ports.DomainStore. The partial unique index
// dkim_keys_one_pending_idx turns a second pending key of an algorithm into
// a unique violation (ErrConflict).
func (v *view) PutDKIMKey(ctx context.Context, orgID model.OrgID, k model.DKIMKey) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckDKIMKey(orgID, &k); err != nil {
		return err
	}
	org, dom, err := domainKey(orgID, k.DomainID)
	if err != nil {
		return err
	}
	var sealed []byte // NULL once erased
	if len(k.PrivateKeySealed) > 0 {
		sealed = k.PrivateKeySealed
	}
	return v.tenantCall(ctx, "put dkim key", orgID, true, func(q *storedb.Queries) error {
		// The composite foreign key (org_id, domain_id) rejects a domain of
		// another tenant as not found.
		return q.PutDKIMKey(ctx, storedb.PutDKIMKeyParams{
			OrgID: org, DomainID: dom, Selector: k.Selector, Algorithm: string(k.Algorithm),
			PublicKey: k.PublicKey, PrivateKeySealed: sealed, Status: string(k.Status), CreatedAt: k.CreatedAt,
			ActivatedAt: nullTime(k.ActivatedAt), PendingVerifiedAt: nullTime(k.PendingVerifiedAt),
			RetiredAt: nullTime(k.RetiredAt), ErasedAt: nullTime(k.ErasedAt),
		})
	})
}

// ListDKIMKeys implements ports.DomainStore.
func (v *view) ListDKIMKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DKIMKey, error) {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return nil, err
	}
	var rows []storedb.DkimKey
	err = v.tenantCall(ctx, "list dkim keys", orgID, false, func(q *storedb.Queries) error {
		if err := requireDomain(ctx, q, org, dom); err != nil {
			return err
		}
		rows, err = q.ListDKIMKeys(ctx, storedb.ListDKIMKeysParams{OrgID: org, DomainID: dom})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DKIMKey, len(rows))
	for i := range rows {
		row := &rows[i]
		var sealed []byte
		if len(row.PrivateKeySealed) > 0 {
			sealed = row.PrivateKeySealed
		}
		out[i] = model.DKIMKey{
			OrgID: toOrgID(row.OrgID), DomainID: model.NewDomainID(model.UUID(row.DomainID)),
			Selector: row.Selector, Algorithm: model.DKIMAlgorithm(row.Algorithm),
			PublicKey: row.PublicKey, PrivateKeySealed: sealed,
			Status: model.DKIMKeyStatus(row.Status), CreatedAt: utc(row.CreatedAt),
			ActivatedAt: optionalTime(row.ActivatedAt), PendingVerifiedAt: optionalTime(row.PendingVerifiedAt),
			RetiredAt: optionalTime(row.RetiredAt), ErasedAt: optionalTime(row.ErasedAt),
		}
	}
	return out, nil
}

// ListDKIMRotationDue implements ports.DomainStore through the SECURITY
// DEFINER concord_dkim_rotation_due (read-only, keyset-paged by domain ID).
func (v *view) ListDKIMRotationDue(ctx context.Context, query model.DKIMRotationQuery) ([]model.DKIMRotationRef, error) {
	if err := query.Validate(); err != nil {
		return nil, err
	}
	after := uuid.Nil
	if query.After != "" {
		var err error
		if after, err = fromModel(query.After.UUID()); err != nil {
			return nil, model.Invalid("after", "must be a domain ID")
		}
	}
	var rows []storedb.ListDKIMRotationDueRow
	err := v.platformCall(ctx, "list dkim rotation due", false, func(qs *storedb.Queries) error {
		var err error
		rows, err = qs.ListDKIMRotationDue(ctx, storedb.ListDKIMRotationDueParams{
			ActiveBefore: query.ActiveBefore, RetiredBefore: query.RetiredBefore, AfterID: after, RowLimit: int64(query.Limit),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.DKIMRotationRef, len(rows))
	for i := range rows {
		out[i] = model.DKIMRotationRef{OrgID: toOrgID(rows[i].OrgID), DomainID: model.NewDomainID(model.UUID(rows[i].ID))}
	}
	return out, nil
}

// maxDomainClaim bounds one ClaimDomainChecks.
const maxDomainClaim = 1000

// ClaimDomainChecks implements ports.DomainStore through the SECURITY
// DEFINER concord_claim_domain_checks (FOR UPDATE SKIP LOCKED: concurrent
// reconcilers never claim the same domain).
func (v *view) ClaimDomainChecks(ctx context.Context, now time.Time, lease time.Duration, pendingSince time.Time, limit int) ([]model.Domain, error) {
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.ClaimDomainChecksRow
	err := v.platformCall(ctx, "claim domain checks", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimDomainChecks(ctx, storedb.ClaimDomainChecksParams{
			ClaimedAt: now, LeaseUntil: now.Add(lease), PendingSince: pendingSince, RowLimit: int64(min(limit, maxDomainClaim)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.Domain, len(rows))
	for i := range rows {
		row := &rows[i]
		out[i] = toDomain(&storedb.Domain{
			ID: row.ID, OrgID: row.OrgID, Name: row.Name, Status: row.Status, VerifyToken: row.VerifyToken,
			DkimSelector: row.DkimSelector, CreatedAt: row.CreatedAt, VerifiedAt: row.VerifiedAt,
			NextCheckAt: row.NextCheckAt, LastCheckedAt: row.LastCheckedAt, CheckFailures: row.CheckFailures,
		})
	}
	return out, nil
}

// ScheduleDomainCheck implements ports.DomainStore.
func (v *view) ScheduleDomainCheck(ctx context.Context, orgID model.OrgID, id model.DomainID, schedule model.DomainCheckSchedule) error {
	org, dom, err := domainKey(orgID, id)
	if err != nil {
		return err
	}
	for _, t := range []struct {
		field string
		at    time.Time
	}{{"claim", schedule.Claim}, {"checked_at", schedule.CheckedAt}, {"next_check_at", schedule.NextCheckAt}} {
		if err := requireTime(t.field, t.at); err != nil {
			return err
		}
	}
	if schedule.Failures < 0 {
		return model.Invalid("failures", "must not be negative")
	}
	return v.tenantCall(ctx, "schedule domain check", orgID, true, func(q *storedb.Queries) error {
		n, err := q.ScheduleDomainCheck(ctx, storedb.ScheduleDomainCheckParams{
			CheckedAt: schedule.CheckedAt, NextCheckAt: schedule.NextCheckAt, Failures: int64(schedule.Failures),
			OrgID: org, ID: dom, Claim: schedule.Claim,
		})
		if err != nil || n > 0 {
			return err
		}
		if err := requireDomain(ctx, q, org, dom); err != nil {
			return err
		}
		return fmt.Errorf("domain check claim: %w", model.ErrConflict)
	})
}
