package memory

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

func cloneDNSConnection(c model.DNSConnection) model.DNSConnection {
	c.CredentialsSealed = slices.Clone(c.CredentialsSealed)
	return c
}

// dnsConnection must be called with s.mu held.
func (s *view) dnsConnection(orgID model.OrgID, domainID model.DomainID) (model.DNSConnection, error) {
	c, ok := s.dnsConns[domainID]
	if !ok || c.OrgID != orgID {
		return model.DNSConnection{}, notFound("dns connection")
	}
	return c, nil
}

// CreateDNSConnection implements ports.DNSConnectionStore.
func (s *view) CreateDNSConnection(ctx context.Context, orgID model.OrgID, connection model.DNSConnection) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckDNSConnection(orgID, &connection); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.domains[connection.DomainID]; !ok || d.OrgID != orgID {
		return notFound("domain")
	}
	if _, dup := s.dnsConns[connection.DomainID]; dup {
		return conflict("dns connection of the domain")
	}
	for k := range s.dnsConns {
		if s.dnsConns[k].ID == connection.ID {
			return conflict("dns connection id")
		}
	}
	connection.UpdatedAt = connection.CreatedAt
	s.dnsConns[connection.DomainID] = cloneDNSConnection(connection)
	return nil
}

// GetDNSConnection implements ports.DNSConnectionStore.
func (s *view) GetDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DNSConnection, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DNSConnection{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, err := s.dnsConnection(orgID, domainID)
	if err != nil {
		return model.DNSConnection{}, err
	}
	return cloneDNSConnection(c), nil
}

func dnsConnectionKey(c model.DNSConnection) sortKey { return sortKey{c.CreatedAt, string(c.ID)} }

// ListDNSConnections implements ports.DNSConnectionStore.
func (s *view) ListDNSConnections(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.DNSConnection], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.DNSConnection]{}, err
	}
	s.mu.RLock()
	var items []model.DNSConnection
	for k := range s.dnsConns {
		if s.dnsConns[k].OrgID == orgID {
			items = append(items, cloneDNSConnection(s.dnsConns[k]))
		}
	}
	s.mu.RUnlock()
	return paginate(items, dnsConnectionKey, true, page)
}

// UpdateDNSConnectionState implements ports.DNSConnectionStore.
func (s *view) UpdateDNSConnectionState(ctx context.Context, orgID model.OrgID, id model.DNSConnectionID, connectionState model.DNSConnectionState) (model.DNSConnection, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DNSConnection{}, err
	}
	if err := model.CheckDNSConnectionState(connectionState); err != nil {
		return model.DNSConnection{}, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var connection model.DNSConnection
	for k := range s.dnsConns {
		if s.dnsConns[k].ID == id && s.dnsConns[k].OrgID == orgID {
			connection = s.dnsConns[k]
		}
	}
	if connection.ID == "" {
		return model.DNSConnection{}, notFound("dns connection")
	}
	connection.Status, connection.LastErrorCode, connection.UpdatedAt = connectionState.Status, connectionState.LastErrorCode, connectionState.At
	if !connectionState.AppliedAt.IsZero() {
		connection.LastAppliedAt = connectionState.AppliedAt
	}
	s.dnsConns[connection.DomainID] = connection
	return cloneDNSConnection(connection), nil
}

// DeleteDNSConnection implements ports.DNSConnectionStore.
func (s *view) DeleteDNSConnection(ctx context.Context, orgID model.OrgID, domainID model.DomainID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.dnsConnection(orgID, domainID); err != nil {
		return err
	}
	delete(s.dnsConns, domainID)
	return nil
}

// dnsLease is a domain's apply lease.
type dnsLease struct {
	org     model.OrgID
	holder  string
	expires time.Time
}

// AcquireDNSApplyLease implements ports.DNSConnectionStore.
func (s *view) AcquireDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string,
	now time.Time, ttl time.Duration,
) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckDNSApplyLease(holder, ttl); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.domains[domainID]; !ok || d.OrgID != orgID {
		return notFound("domain")
	}
	if l, ok := s.dnsLeases[domainID]; ok && l.holder != holder && l.expires.After(now) {
		return conflict("dns apply lease of the domain")
	}
	s.dnsLeases[domainID] = dnsLease{org: orgID, holder: holder, expires: now.Add(ttl)}
	return nil
}

// ReleaseDNSApplyLease implements ports.DNSConnectionStore.
func (s *view) ReleaseDNSApplyLease(ctx context.Context, orgID model.OrgID, domainID model.DomainID, holder string) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.dnsLeases[domainID]; ok && l.org == orgID && l.holder == holder {
		delete(s.dnsLeases, domainID)
	}
	return nil
}
