//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// Organizations are reached under their own tenant: a transaction bound to
// the organization's ID sees exactly that row (policy org_self).

// CreateOrganization implements ports.OrganizationStore.
func (v *view) CreateOrganization(ctx context.Context, org model.Organization) error {
	if org.ID == "" || org.Slug == "" {
		return model.Invalid("organization", "id and slug are required")
	}
	if err := requireTime("created_at", org.CreatedAt); err != nil {
		return err
	}
	tier := org.TrustTier
	if tier == "" {
		tier = model.TrustProbation
	}
	if !tier.Valid() {
		return model.Invalid("trust_tier", "unknown trust tier")
	}
	if org.DailySendQuota < 0 {
		return model.Invalid("daily_send_quota", "must not be negative")
	}
	id, err := orgUUID(org.ID)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create organization", org.ID, true, func(q *storedb.Queries) error {
		return q.CreateOrganization(ctx, storedb.CreateOrganizationParams{
			ID: id, Slug: org.Slug, Name: org.Name, TrustTier: string(tier),
			DailySendQuota: int64(org.DailySendQuota), CreatedAt: org.CreatedAt,
		})
	})
}

// GetOrganization implements ports.OrganizationStore.
func (v *view) GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	u, err := orgUUID(id)
	if err != nil {
		return model.Organization{}, notFound("organization")
	}
	var row storedb.GetOrganizationRow
	err = v.tenantCall(ctx, "get organization", id, false, func(q *storedb.Queries) error {
		row, err = q.GetOrganization(ctx, u)
		return err
	})
	if err != nil {
		return model.Organization{}, err
	}
	return model.Organization{
		ID: toOrgID(row.ID), Slug: row.Slug, Name: row.Name, TrustTier: model.TrustTier(row.TrustTier),
		DailySendQuota: int(row.DailySendQuota), CreatedAt: utc(row.CreatedAt),
	}, nil
}

// requireOrganization reports ErrNotFound when the tenant's organization row
// is absent (tables without a foreign key to organizations).
func requireOrganization(ctx context.Context, q *storedb.Queries, org uuid.UUID) error {
	ok, err := q.OrganizationExists(ctx, org)
	if err != nil {
		return fmt.Errorf("organization exists: %w", err)
	}
	if !ok {
		return notFound("organization")
	}
	return nil
}

func notFound(what string) error { return fmt.Errorf("postgres: %s: %w", what, model.ErrNotFound) }

func toCredential(row *storedb.Credential) model.Credential {
	var scopes []model.Scope
	if len(row.Scopes) > 0 {
		scopes = make([]model.Scope, len(row.Scopes))
		for i, s := range row.Scopes {
			scopes[i] = model.Scope(s)
		}
	}
	return model.Credential{
		ID:          model.NewCredentialID(model.UUID(row.ID)),
		OrgID:       toOrgID(row.OrgID),
		Name:        row.Name,
		Kind:        model.CredentialKind(row.Kind),
		KeyID:       row.KeyID,
		SecretHash:  row.SecretHash,
		Scopes:      scopes,
		DomainID:    toOptionalDomainID(row.DomainID),
		AllowedFrom: derefString(row.AllowedFrom),
		CreatedAt:   utc(row.CreatedAt),
		LastUsedAt:  optionalTime(row.LastUsedAt),
		RevokedAt:   optionalTime(row.RevokedAt),
	}
}

func credentialParams(orgID model.OrgID, credential *model.Credential) (storedb.CreateCredentialParams, error) {
	if credential.ID == "" || credential.KeyID == "" || orgID == "" || credential.OrgID != orgID {
		return storedb.CreateCredentialParams{}, model.Invalid("credential", "id and key_id are required and org_id must match the tenant")
	}
	if err := requireTime("created_at", credential.CreatedAt); err != nil {
		return storedb.CreateCredentialParams{}, err
	}
	if !credential.Kind.Valid() {
		return storedb.CreateCredentialParams{}, model.Invalid("kind", "unknown credential kind")
	}
	scopes := make([]string, len(credential.Scopes))
	for i, s := range credential.Scopes {
		if !s.Valid() {
			return storedb.CreateCredentialParams{}, model.Invalid("scopes", "unknown scope")
		}
		scopes[i] = string(s)
	}
	id, err := fromModel(credential.ID.UUID())
	if err != nil {
		return storedb.CreateCredentialParams{}, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return storedb.CreateCredentialParams{}, err
	}
	domain, err := optionalUUID(credential.DomainID, model.DomainID.UUID)
	if err != nil {
		return storedb.CreateCredentialParams{}, err
	}
	return storedb.CreateCredentialParams{
		ID: id, OrgID: org, Name: credential.Name, Kind: string(credential.Kind), KeyID: credential.KeyID, SecretHash: credential.SecretHash,
		Scopes: scopes, DomainID: domain, AllowedFrom: nullString(credential.AllowedFrom), CreatedAt: credential.CreatedAt,
	}, nil
}

// CreateCredential implements ports.CredentialStore.
func (v *view) CreateCredential(ctx context.Context, orgID model.OrgID, c model.Credential) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	params, err := credentialParams(orgID, &c)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "create credential", orgID, true, func(q *storedb.Queries) error {
		return q.CreateCredential(ctx, params)
	})
}

// GetCredentialByKeyID implements ports.CredentialStore. It is the only
// cross-tenant lookup (SECURITY DEFINER concord_credential_by_key_id).
func (v *view) GetCredentialByKeyID(ctx context.Context, keyID string) (model.Credential, error) {
	var row storedb.Credential
	err := v.platformCall(ctx, "get credential by key id", false, func(q *storedb.Queries) error {
		var err error
		row, err = q.GetCredentialByKeyID(ctx, keyID)
		return err
	})
	if err != nil {
		return model.Credential{}, err
	}
	return toCredential(&row), nil
}

// credentialKey parses the tenant and credential ID of a lookup; a
// malformed ID can match nothing.
func credentialKey(orgID model.OrgID, id model.CredentialID) (org, cred uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if cred, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("credential")
	}
	return org, cred, nil
}

// GetCredential implements ports.CredentialStore.
func (v *view) GetCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) (model.Credential, error) {
	org, cred, err := credentialKey(orgID, id)
	if err != nil {
		return model.Credential{}, err
	}
	var row storedb.Credential
	err = v.tenantCall(ctx, "get credential", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetCredential(ctx, storedb.GetCredentialParams{OrgID: org, ID: cred})
		return err
	})
	if err != nil {
		return model.Credential{}, err
	}
	return toCredential(&row), nil
}

// RevokeCredential implements ports.CredentialStore.
func (v *view) RevokeCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, at time.Time) (model.Credential, error) {
	org, cred, err := credentialKey(orgID, id)
	if err != nil {
		return model.Credential{}, err
	}
	if err := requireTime("revoked_at", at); err != nil {
		return model.Credential{}, err
	}
	var row storedb.Credential
	err = v.tenantCall(ctx, "revoke credential", orgID, true, func(q *storedb.Queries) error {
		row, err = q.RevokeCredential(ctx, storedb.RevokeCredentialParams{RevokedAt: at, OrgID: org, ID: cred})
		return err
	})
	if err != nil {
		return model.Credential{}, err
	}
	return toCredential(&row), nil
}

// TouchCredential implements ports.CredentialStore.
func (v *view) TouchCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, at time.Time) error {
	org, cred, err := credentialKey(orgID, id)
	if err != nil {
		return err
	}
	if err := requireTime("last_used_at", at); err != nil {
		return err
	}
	return v.tenantCall(ctx, "touch credential", orgID, true, func(q *storedb.Queries) error {
		n, err := q.TouchCredential(ctx, storedb.TouchCredentialParams{UsedAt: at, OrgID: org, ID: cred})
		if err == nil && n == 0 {
			return notFound("credential")
		}
		return err
	})
}

// ListCredentials implements ports.CredentialStore.
func (v *view) ListCredentials(ctx context.Context, orgID model.OrgID, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Credential]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Credential]{}, err
	}
	var rows []storedb.Credential
	err = v.tenantCall(ctx, "list credentials", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListCredentials(ctx, storedb.ListCredentialsParams{
			OrgID: org, IncludeRevoked: includeRevoked, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Credential]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.Credential) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.Credential) model.Credential { return toCredential(&r) }), nil
}
