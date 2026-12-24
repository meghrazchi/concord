//nolint:wrapcheck // storedb errors are returned to IdentityStore.run, which translates them with mapErr.
package postgres

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// PutSSOConfig implements ports.SSOStore.
func (s *IdentityStore) PutSSOConfig(ctx context.Context, config model.SSOConfig) error {
	if err := ports.ValidateSSOConfig(config); err != nil {
		return err
	}
	org, err := lookupUUID(config.OrgID, parseOrg, "organization")
	if err != nil {
		return err
	}
	by, err := userUUID(config.UpdatedBy)
	if err != nil {
		return model.Invalid("updated_by", "is not a user ID")
	}
	return s.run(ctx, "put sso config", func(q *storedb.Queries) error {
		return q.PutSSOConfig(ctx, storedb.PutSSOConfigParams{
			OrgID: org, Issuer: config.Issuer, ClientID: config.ClientID, ClientSecretEnc: config.ClientSecretSealed,
			EmailDomain: config.EmailDomain, DefaultRole: string(config.DefaultRole), Enabled: config.Enabled,
			TrustIdpMfa: config.TrustIDPMFA, UpdatedBy: by, UpdatedAt: config.UpdatedAt,
		})
	})
}

func toSSOConfig(r *storedb.OrgSsoConfig) model.SSOConfig {
	return model.SSOConfig{
		OrgID: model.NewOrgID(model.UUID(r.OrgID)), Issuer: r.Issuer, ClientID: r.ClientID,
		ClientSecretSealed: r.ClientSecretEnc, EmailDomain: r.EmailDomain, DefaultRole: model.Role(r.DefaultRole),
		Enabled: r.Enabled, TrustIDPMFA: r.TrustIdpMfa, UpdatedBy: toUserID(r.UpdatedBy), UpdatedAt: utc(r.UpdatedAt),
	}
}

// GetSSOConfig implements ports.SSOStore.
func (s *IdentityStore) GetSSOConfig(ctx context.Context, orgID model.OrgID) (model.SSOConfig, error) {
	org, err := lookupUUID(orgID, parseOrg, "sso config")
	if err != nil {
		return model.SSOConfig{}, err
	}
	var row storedb.OrgSsoConfig
	err = s.run(ctx, "get sso config", func(q *storedb.Queries) error {
		var err error
		row, err = q.GetSSOConfig(ctx, org)
		return err
	})
	if err != nil {
		return model.SSOConfig{}, err
	}
	return toSSOConfig(&row), nil
}

// DeleteSSOConfig implements ports.SSOStore.
func (s *IdentityStore) DeleteSSOConfig(ctx context.Context, orgID model.OrgID) error {
	org, err := lookupUUID(orgID, parseOrg, "sso config")
	if err != nil {
		return err
	}
	return s.run(ctx, "delete sso config", func(q *storedb.Queries) error {
		return one(q.DeleteSSOConfig(ctx, org))
	})
}

// ListSSOConfigsByEmailDomain implements ports.SSOStore.
func (s *IdentityStore) ListSSOConfigsByEmailDomain(ctx context.Context, domain string) ([]model.SSOConfig, error) {
	out := []model.SSOConfig{}
	err := s.run(ctx, "list sso configs", func(q *storedb.Queries) error {
		rows, err := q.ListSSOConfigsByEmailDomain(ctx, storedb.ListSSOConfigsByEmailDomainParams{
			EmailDomain: domain, RowLimit: ports.MaxSSOConfigsPerDomain,
		})
		if err != nil {
			return err
		}
		out = out[:0]
		for i := range rows {
			out = append(out, toSSOConfig(&rows[i]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateSSOLogin implements ports.SSOStore.
func (s *IdentityStore) CreateSSOLogin(ctx context.Context, login model.SSOLogin) error {
	if err := ports.ValidateSSOLogin(login); err != nil {
		return err
	}
	org, err := lookupUUID(login.OrgID, parseOrg, "organization")
	if err != nil {
		return err
	}
	return s.run(ctx, "create sso login", func(q *storedb.Queries) error {
		if err := q.DeleteExpiredSSOLogins(ctx, login.CreatedAt); err != nil {
			return err
		}
		return q.CreateSSOLogin(ctx, storedb.CreateSSOLoginParams{
			StateHash: login.StateHash, OrgID: org, Nonce: login.Nonce, CodeVerifier: login.CodeVerifier,
			CreatedAt: login.CreatedAt, ExpiresAt: login.ExpiresAt,
		})
	})
}

// ConsumeSSOLogin implements ports.SSOStore.
func (s *IdentityStore) ConsumeSSOLogin(ctx context.Context, stateHash []byte, now time.Time) (model.SSOLogin, error) {
	var row storedb.OrgSsoLogin
	err := s.run(ctx, "consume sso login", func(q *storedb.Queries) error {
		var err error
		row, err = q.ConsumeSSOLogin(ctx, storedb.ConsumeSSOLoginParams{StateHash: stateHash, Now: now})
		return err
	})
	if err != nil {
		return model.SSOLogin{}, err
	}
	return model.SSOLogin{
		StateHash: row.StateHash, OrgID: model.NewOrgID(model.UUID(row.OrgID)), Nonce: row.Nonce,
		CodeVerifier: row.CodeVerifier, CreatedAt: utc(row.CreatedAt), ExpiresAt: utc(row.ExpiresAt),
	}, nil
}
