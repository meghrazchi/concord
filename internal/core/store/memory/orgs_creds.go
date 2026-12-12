package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CreateOrganization implements ports.OrganizationStore.
func (s *view) CreateOrganization(ctx context.Context, org model.Organization) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(org.ID); err != nil {
		return err
	}
	if org.ID == "" || org.Slug == "" {
		return model.Invalid("organization", "id and slug are required")
	}
	if err := requireTime("created_at", org.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.orgs[org.ID]; dup {
		return conflict("organization id")
	}
	if _, dup := s.slugs[fold(org.Slug)]; dup {
		return conflict("organization slug")
	}
	s.orgs[org.ID] = org
	s.slugs[fold(org.Slug)] = org.ID
	return nil
}

// GetOrganization implements ports.OrganizationStore.
func (s *view) GetOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	if err := s.live(ctx); err != nil {
		return model.Organization{}, err
	}
	if err := s.scope(id); err != nil {
		return model.Organization{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.organization(id)
}

func cloneCredential(c model.Credential) model.Credential {
	c.Scopes = slices.Clone(c.Scopes)
	return c
}

// CreateCredential implements ports.CredentialStore.
func (s *view) CreateCredential(ctx context.Context, orgID model.OrgID, credential model.Credential) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if credential.ID == "" || credential.KeyID == "" || !sameTenant(orgID, credential.OrgID) {
		return model.Invalid("credential", "id and key_id are required and org_id must match the tenant")
	}
	if err := requireTime("created_at", credential.CreatedAt); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(credential.OrgID); err != nil {
		return err
	}
	if _, dup := s.creds[credential.ID]; dup {
		return conflict("credential id")
	}
	if _, dup := s.keyIDs[credential.KeyID]; dup {
		return conflict("credential key id")
	}
	s.creds[credential.ID] = cloneCredential(credential)
	s.keyIDs[credential.KeyID] = credential.ID
	return nil
}

// GetCredentialByKeyID implements ports.CredentialStore.
func (s *view) GetCredentialByKeyID(ctx context.Context, keyID string) (model.Credential, error) {
	if err := s.live(ctx); err != nil {
		return model.Credential{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.keyIDs[keyID]
	if !ok || s.scope(s.creds[id].OrgID) != nil {
		return model.Credential{}, notFound("credential")
	}
	return cloneCredential(s.creds[id]), nil
}

// credential must be called with s.mu held.
func (s *view) credential(orgID model.OrgID, id model.CredentialID) (model.Credential, error) {
	c, ok := s.creds[id]
	if !ok || c.OrgID != orgID {
		return model.Credential{}, notFound("credential")
	}
	return c, nil
}

// GetCredential implements ports.CredentialStore.
func (s *view) GetCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID) (model.Credential, error) {
	if err := s.live(ctx); err != nil {
		return model.Credential{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Credential{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, err := s.credential(orgID, id)
	if err != nil {
		return model.Credential{}, err
	}
	return cloneCredential(c), nil
}

// RevokeCredential implements ports.CredentialStore.
func (s *view) RevokeCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, revokedAt time.Time) (model.Credential, error) {
	if err := s.live(ctx); err != nil {
		return model.Credential{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Credential{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.credential(orgID, id)
	if err != nil {
		return model.Credential{}, err
	}
	if !c.Revoked() {
		c.RevokedAt = revokedAt
		s.creds[id] = c
	}
	return cloneCredential(c), nil
}

// RevokeDomainCredentials implements ports.CredentialStore.
func (s *view) RevokeDomainCredentials(ctx context.Context, orgID model.OrgID, domainID model.DomainID, revokedAt time.Time) ([]model.CredentialID, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	if err := requireTime("revoked_at", revokedAt); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	revoked := make([]model.CredentialID, 0)
	for id := range s.creds {
		if c := s.creds[id]; c.OrgID == orgID && c.DomainID == domainID && !c.Revoked() {
			c.RevokedAt = revokedAt
			s.creds[id] = c
			revoked = append(revoked, id)
		}
	}
	slices.Sort(revoked)
	return revoked, nil
}

// TouchCredential implements ports.CredentialStore.
func (s *view) TouchCredential(ctx context.Context, orgID model.OrgID, id model.CredentialID, usedAt time.Time) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.credential(orgID, id)
	if err != nil {
		return err
	}
	if usedAt.After(c.LastUsedAt) {
		c.LastUsedAt = usedAt
		s.creds[id] = c
	}
	return nil
}

// ListCredentials implements ports.CredentialStore.
func (s *view) ListCredentials(ctx context.Context, orgID model.OrgID, includeRevoked bool, page model.PageRequest) (model.Page[model.Credential], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Credential]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Credential]{}, err
	}
	s.mu.RLock()
	items := make([]model.Credential, 0)
	for id := range s.creds {
		if c := s.creds[id]; c.OrgID == orgID && (includeRevoked || !c.Revoked()) {
			items = append(items, cloneCredential(c))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(c model.Credential) sortKey { return sortKey{c.CreatedAt, string(c.ID)} }, true, page)
}
