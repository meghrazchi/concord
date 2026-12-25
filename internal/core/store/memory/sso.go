package memory

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// The single sign-on part of Identity (ports.SSOStore).

func cloneSSOConfig(c model.SSOConfig) model.SSOConfig {
	c.ClientSecretSealed = bytes.Clone(c.ClientSecretSealed)
	return c
}

func (s *Identity) organizationExists(ctx context.Context, id model.OrgID) error {
	if s.orgs == nil {
		return nil
	}
	if _, err := s.orgs.GetOrganization(ctx, id); err != nil {
		return notFound("organization")
	}
	return nil
}

// PutSSOConfig implements ports.SSOStore.
func (s *Identity) PutSSOConfig(ctx context.Context, config model.SSOConfig) error {
	if err := ports.ValidateSSOConfig(config); err != nil {
		return err //nolint:wrapcheck // the port's own error.
	}
	if err := s.organizationExists(ctx, config.OrgID); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	s.ssoConfigs[config.OrgID] = cloneSSOConfig(config)
	return nil
}

// GetSSOConfig implements ports.SSOStore.
func (s *Identity) GetSSOConfig(ctx context.Context, orgID model.OrgID) (model.SSOConfig, error) {
	if err := s.lock(ctx); err != nil {
		return model.SSOConfig{}, err
	}
	defer s.mu.Unlock()
	config, ok := s.ssoConfigs[orgID]
	if !ok {
		return model.SSOConfig{}, notFound("sso config")
	}
	return cloneSSOConfig(config), nil
}

// DeleteSSOConfig implements ports.SSOStore.
func (s *Identity) DeleteSSOConfig(ctx context.Context, orgID model.OrgID) error {
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	if _, ok := s.ssoConfigs[orgID]; !ok {
		return notFound("sso config")
	}
	delete(s.ssoConfigs, orgID)
	return nil
}

// ListSSOConfigsByEmailDomain implements ports.SSOStore.
func (s *Identity) ListSSOConfigsByEmailDomain(ctx context.Context, domain string) ([]model.SSOConfig, error) {
	if err := s.lock(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()
	out := []model.SSOConfig{}
	for org := range s.ssoConfigs {
		config := s.ssoConfigs[org]
		if config.Enabled && config.EmailDomain == domain {
			out = append(out, cloneSSOConfig(config))
		}
	}
	slices.SortFunc(out, func(a, b model.SSOConfig) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(string(a.OrgID), string(b.OrgID))
	})
	return out[:min(len(out), ports.MaxSSOConfigsPerDomain)], nil
}

// CreateSSOLogin implements ports.SSOStore.
func (s *Identity) CreateSSOLogin(ctx context.Context, login model.SSOLogin) error {
	if err := ports.ValidateSSOLogin(login); err != nil {
		return err //nolint:wrapcheck // the port's own error.
	}
	if err := s.organizationExists(ctx, login.OrgID); err != nil {
		return err
	}
	if err := s.lock(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()
	for hash := range s.ssoLogins {
		if s.ssoLogins[hash].ExpiresAt.Before(login.CreatedAt) {
			delete(s.ssoLogins, hash)
		}
	}
	if _, ok := s.ssoLogins[string(login.StateHash)]; ok {
		return conflict("sso login")
	}
	login.StateHash = bytes.Clone(login.StateHash)
	s.ssoLogins[string(login.StateHash)] = login
	return nil
}

// ConsumeSSOLogin implements ports.SSOStore.
func (s *Identity) ConsumeSSOLogin(ctx context.Context, stateHash []byte, now time.Time) (model.SSOLogin, error) {
	if err := s.lock(ctx); err != nil {
		return model.SSOLogin{}, err
	}
	defer s.mu.Unlock()
	login, ok := s.ssoLogins[string(stateHash)]
	if !ok || !now.Before(login.ExpiresAt) {
		return model.SSOLogin{}, notFound("sso login")
	}
	delete(s.ssoLogins, string(stateHash))
	return login, nil
}
