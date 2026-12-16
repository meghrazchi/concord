package memory

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
)

// maxInboundDomainsPage is the largest page of ListInboundDomains.
const maxInboundDomainsPage = 1000

// addrKey is a domain's address claim (inbox_addresses): a domain belongs
// to one organization, so the domain and the local part identify it.
type addrKey struct {
	domain model.DomainID
	local  string
}

// inboxTables holds the inbox desired state. Values are never changed in
// place (updates store a new value), so a shallow clone is a copy.
type inboxTables struct {
	inboundSettings map[model.DomainID]model.InboundSettings
	mailboxes       map[model.MailboxID]model.Mailbox
	aliases         map[model.AliasID]model.Alias
	routes          map[model.InboundRouteID]model.InboundRoute
	appPasswords    map[model.AppPasswordID]model.AppPassword
	shares          map[shareKey]model.MailboxShare
	dataRequests    map[model.MailboxDataRequestID]model.MailboxDataRequest
	addresses       map[addrKey]struct{}
}

func newInboxTables() inboxTables {
	return inboxTables{
		inboundSettings: map[model.DomainID]model.InboundSettings{},
		mailboxes:       map[model.MailboxID]model.Mailbox{},
		aliases:         map[model.AliasID]model.Alias{},
		routes:          map[model.InboundRouteID]model.InboundRoute{},
		appPasswords:    map[model.AppPasswordID]model.AppPassword{},
		shares:          map[shareKey]model.MailboxShare{},
		dataRequests:    map[model.MailboxDataRequestID]model.MailboxDataRequest{},
		addresses:       map[addrKey]struct{}{},
	}
}

func (t *inboxTables) clone() inboxTables {
	return inboxTables{
		inboundSettings: maps.Clone(t.inboundSettings),
		mailboxes:       maps.Clone(t.mailboxes),
		aliases:         maps.Clone(t.aliases),
		routes:          maps.Clone(t.routes),
		appPasswords:    maps.Clone(t.appPasswords),
		shares:          maps.Clone(t.shares),
		dataRequests:    maps.Clone(t.dataRequests),
		addresses:       maps.Clone(t.addresses),
	}
}

func cloneAlias(a model.Alias) model.Alias {
	a.Targets = slices.Clone(a.Targets)
	return a
}

func cloneRoute(r model.InboundRoute) model.InboundRoute {
	r.SecretSealed = slices.Clone(r.SecretSealed)
	return r
}

// ownsDomain must be called with s.mu held.
func (s *view) ownsDomain(orgID model.OrgID, id model.DomainID) bool {
	d, ok := s.domains[id]
	return ok && d.OrgID == orgID
}

// GetInboundSettings implements ports.InboxStore.
func (s *view) GetInboundSettings(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.InboundSettings, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.InboundSettings{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.inbox.inboundSettings[domainID]
	if !ok || st.OrgID != orgID {
		return model.InboundSettings{}, notFound("inbound settings")
	}
	return st, nil
}

// PutInboundSettings implements ports.InboxStore.
func (s *view) PutInboundSettings(ctx context.Context, orgID model.OrgID, settings model.InboundSettings) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckInboundSettings(orgID, &settings); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ownsDomain(orgID, settings.DomainID) {
		return notFound("domain")
	}
	s.inbox.inboundSettings[settings.DomainID] = settings
	return nil
}

// ListInboundDomains implements ports.InboxStore.
func (s *view) ListInboundDomains(ctx context.Context, shard string, after model.DomainID, limit int) ([]model.InboundDomain, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := checkInboundDomainsQuery(shard, after, limit); err != nil {
		return nil, err
	}
	s.mu.RLock()
	var out []model.InboundDomain
	for id, st := range s.inbox.inboundSettings {
		if !s.listed(st, shard) || (after != "" && id <= after) {
			continue
		}
		if d, ok := s.domains[id]; ok {
			out = append(out, model.InboundDomain{OrgID: d.OrgID, DomainID: d.ID, Name: d.Name})
		}
	}
	s.mu.RUnlock()
	slices.SortFunc(out, func(a, b model.InboundDomain) int { return cmp.Compare(a.DomainID, b.DomainID) })
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []model.InboundDomain{}
	}
	return out, nil
}

// checkInboundDomainsQuery validates the arguments of ListInboundDomains.
func checkInboundDomainsQuery(shard string, after model.DomainID, limit int) error {
	if !model.ValidShard(shard) {
		return model.Invalid("shard", "must be 1-32 characters [a-z0-9-]")
	}
	if limit < 1 || limit > maxInboundDomainsPage {
		return model.Invalid("limit", "must be between 1 and 1000")
	}
	if after != "" {
		if _, err := after.UUID(); err != nil {
			return fmt.Errorf("memory: %w", err)
		}
	}
	return nil
}

// listed reports whether ListInboundDomains returns st on shard: enabled
// there and, in a transaction view, of its tenant.
func (s *view) listed(st model.InboundSettings, shard string) bool {
	return st.Enabled && st.Shard == shard && (s.tenant == "" || st.OrgID == s.tenant)
}

// claimAddress takes a domain's address; must be called with s.mu held.
func (s *view) claimAddress(orgID model.OrgID, domainID model.DomainID, local string) error {
	if !s.ownsDomain(orgID, domainID) {
		return notFound("domain")
	}
	if _, taken := s.inbox.addresses[addrKey{domainID, local}]; taken {
		return conflict("address of the domain")
	}
	return nil
}

// CreateMailbox implements ports.InboxStore.
func (s *view) CreateMailbox(ctx context.Context, orgID model.OrgID, mailbox model.Mailbox) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckMailbox(orgID, &mailbox); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimAddress(orgID, mailbox.DomainID, mailbox.LocalPart); err != nil {
		return err
	}
	if _, dup := s.inbox.mailboxes[mailbox.ID]; dup {
		return conflict("mailbox id")
	}
	s.inbox.addresses[addrKey{mailbox.DomainID, mailbox.LocalPart}] = struct{}{}
	s.inbox.mailboxes[mailbox.ID] = mailbox
	return nil
}

// LockMailboxCreation implements ports.InboxStore. Transactions are
// serialized, so only the tenant is checked.
func (s *view) LockMailboxCreation(ctx context.Context, orgID model.OrgID) error {
	return s.begin(ctx, orgID)
}

// CountMailboxes implements ports.InboxStore.
func (s *view) CountMailboxes(ctx context.Context, orgID model.OrgID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for id := range s.inbox.mailboxes {
		if s.inbox.mailboxes[id].OrgID == orgID {
			count++
		}
	}
	return count, nil
}

// mailbox must be called with s.mu held.
func (s *view) mailbox(orgID model.OrgID, domainID model.DomainID, id model.MailboxID) (model.Mailbox, error) {
	m, ok := s.inbox.mailboxes[id]
	if !ok || m.OrgID != orgID || (domainID != "" && m.DomainID != domainID) {
		return model.Mailbox{}, notFound("mailbox")
	}
	return m, nil
}

// GetMailbox implements ports.InboxStore.
func (s *view) GetMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) (model.Mailbox, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Mailbox{}, err
	}
	if domainID == "" {
		return model.Mailbox{}, notFound("mailbox")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mailbox(orgID, domainID, id)
}

// GetMailboxByLocalPart implements ports.InboxStore.
func (s *view) GetMailboxByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Mailbox, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Mailbox{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id := range s.inbox.mailboxes {
		if m := s.inbox.mailboxes[id]; m.OrgID == orgID && m.DomainID == domainID && m.LocalPart == localPart {
			return m, nil
		}
	}
	return model.Mailbox{}, notFound("mailbox")
}

// ListMailboxes implements ports.InboxStore.
func (s *view) ListMailboxes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Mailbox], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.Mailbox]{}, err
	}
	s.mu.RLock()
	var items []model.Mailbox
	for id := range s.inbox.mailboxes {
		if m := s.inbox.mailboxes[id]; m.OrgID == orgID && m.DomainID == domainID {
			items = append(items, m)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(m model.Mailbox) sortKey { return sortKey{m.CreatedAt, string(m.ID)} }, true, page)
}

// UpdateMailbox implements ports.InboxStore.
func (s *view) UpdateMailbox(ctx context.Context, orgID model.OrgID, mailbox model.Mailbox) (model.Mailbox, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Mailbox{}, err
	}
	switch {
	case mailbox.QuotaBytes < model.MinMailboxQuota || mailbox.QuotaBytes > model.MaxMailboxQuota:
		return model.Mailbox{}, model.Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
	case mailbox.UpdatedAt.IsZero():
		return model.Mailbox{}, model.Invalid("updated_at", "must be set")
	}
	if err := model.CheckRetentionDays(mailbox.RetentionDays); err != nil {
		return model.Mailbox{}, fmt.Errorf("memory: %w", err)
	}
	if mailbox.OwnerUserID != "" {
		if _, err := model.ParseUserID(string(mailbox.OwnerUserID)); err != nil {
			return model.Mailbox{}, fmt.Errorf("memory: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.mailbox(orgID, "", mailbox.ID)
	if err != nil {
		return model.Mailbox{}, err
	}
	cur.QuotaBytes, cur.OwnerUserID, cur.Active = mailbox.QuotaBytes, mailbox.OwnerUserID, mailbox.Active
	cur.RetentionDays = mailbox.RetentionDays
	cur.Status, cur.StatusReason, cur.UpdatedAt = model.MailboxProvisioning, "", mailbox.UpdatedAt
	s.inbox.mailboxes[cur.ID] = cur
	return cur, nil
}

// SetMailboxStatus implements ports.InboxStore.
func (s *view) SetMailboxStatus(ctx context.Context, orgID model.OrgID, id model.MailboxID, report model.MailboxStatusReport) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	if err := model.CheckMailboxStatusReport(report); err != nil {
		return false, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.mailbox(orgID, "", id)
	if err != nil {
		return false, err
	}
	if !cur.UpdatedAt.Equal(report.ObservedUpdatedAt) {
		return false, nil
	}
	cur.Status, cur.StatusReason = report.Status, report.Reason
	s.inbox.mailboxes[id] = cur
	return true, nil
}

// DeleteMailbox implements ports.InboxStore.
func (s *view) DeleteMailbox(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.MailboxID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if domainID == "" {
		return notFound("mailbox")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mailbox, err := s.mailbox(orgID, domainID, id)
	if err != nil {
		return err
	}
	delete(s.inbox.mailboxes, id)
	for apID := range s.inbox.appPasswords { // ON DELETE CASCADE
		if s.inbox.appPasswords[apID].MailboxID == id {
			delete(s.inbox.appPasswords, apID)
		}
	}
	for key := range s.inbox.shares { // ON DELETE CASCADE
		if key.mailbox == id || key.grantee == id {
			delete(s.inbox.shares, key)
		}
	}
	for requestID := range s.inbox.dataRequests { // ON DELETE CASCADE
		if s.inbox.dataRequests[requestID].MailboxID == id {
			delete(s.inbox.dataRequests, requestID)
		}
	}
	delete(s.inbox.addresses, addrKey{mailbox.DomainID, mailbox.LocalPart})
	return nil
}

// CreateAlias implements ports.InboxStore.
func (s *view) CreateAlias(ctx context.Context, orgID model.OrgID, alias model.Alias) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckAlias(orgID, &alias); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.claimAddress(orgID, alias.DomainID, alias.LocalPart); err != nil {
		return err
	}
	if _, dup := s.inbox.aliases[alias.ID]; dup {
		return conflict("alias id")
	}
	s.inbox.addresses[addrKey{alias.DomainID, alias.LocalPart}] = struct{}{}
	s.inbox.aliases[alias.ID] = cloneAlias(alias)
	return nil
}

// GetAliasByLocalPart implements ports.InboxStore.
func (s *view) GetAliasByLocalPart(ctx context.Context, orgID model.OrgID, domainID model.DomainID, localPart string) (model.Alias, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Alias{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.inbox.aliases {
		if a.OrgID == orgID && a.DomainID == domainID && a.LocalPart == localPart {
			return cloneAlias(a), nil
		}
	}
	return model.Alias{}, notFound("alias")
}

// ListAliases implements ports.InboxStore.
func (s *view) ListAliases(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.Alias], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.Alias]{}, err
	}
	s.mu.RLock()
	var items []model.Alias
	for _, a := range s.inbox.aliases {
		if a.OrgID == orgID && a.DomainID == domainID {
			items = append(items, cloneAlias(a))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(a model.Alias) sortKey { return sortKey{a.CreatedAt, string(a.ID)} }, true, page)
}

// DeleteAlias implements ports.InboxStore.
func (s *view) DeleteAlias(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.AliasID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.inbox.aliases[id]
	if !ok || a.OrgID != orgID || a.DomainID != domainID {
		return notFound("alias")
	}
	delete(s.inbox.aliases, id)
	delete(s.inbox.addresses, addrKey{a.DomainID, a.LocalPart})
	return nil
}

// CreateInboundRoute implements ports.InboxStore.
func (s *view) CreateInboundRoute(ctx context.Context, orgID model.OrgID, route model.InboundRoute) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckInboundRoute(orgID, &route); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ownsDomain(orgID, route.DomainID) {
		return notFound("domain")
	}
	if _, dup := s.inbox.routes[route.ID]; dup {
		return conflict("inbound route id")
	}
	for id := range s.inbox.routes {
		if o := s.inbox.routes[id]; o.DomainID == route.DomainID && o.Pattern == route.Pattern {
			return conflict("inbound route pattern of the domain")
		}
	}
	s.inbox.routes[route.ID] = cloneRoute(route)
	return nil
}

// GetInboundRoute implements ports.InboxStore.
func (s *view) GetInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) (model.InboundRoute, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.InboundRoute{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.inbox.routes[id]
	if !ok || r.OrgID != orgID || r.DomainID != domainID {
		return model.InboundRoute{}, notFound("inbound route")
	}
	return cloneRoute(r), nil
}

// ListInboundRoutes implements ports.InboxStore.
func (s *view) ListInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID, page model.PageRequest) (model.Page[model.InboundRoute], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.InboundRoute]{}, err
	}
	s.mu.RLock()
	var items []model.InboundRoute
	for id := range s.inbox.routes {
		if r := s.inbox.routes[id]; r.OrgID == orgID && r.DomainID == domainID {
			items = append(items, cloneRoute(r))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(r model.InboundRoute) sortKey { return sortKey{r.CreatedAt, string(r.ID)} }, true, page)
}

// CountInboundRoutes implements ports.InboxStore.
func (s *view) CountInboundRoutes(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for id := range s.inbox.routes {
		if r := s.inbox.routes[id]; r.OrgID == orgID && r.DomainID == domainID {
			n++
		}
	}
	return n, nil
}

// CountDomainInboxObjects implements ports.InboxStore.
func (s *view) CountDomainInboxObjects(ctx context.Context, orgID model.OrgID, domainID model.DomainID) (model.DomainInboxCounts, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.DomainInboxCounts{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var counts model.DomainInboxCounts
	for id := range s.inbox.mailboxes {
		if m := s.inbox.mailboxes[id]; m.OrgID == orgID && m.DomainID == domainID {
			counts.Mailboxes++
		}
	}
	for id := range s.inbox.aliases {
		if a := s.inbox.aliases[id]; a.OrgID == orgID && a.DomainID == domainID {
			counts.Aliases++
		}
	}
	for id := range s.inbox.routes {
		if r := s.inbox.routes[id]; r.OrgID == orgID && r.DomainID == domainID {
			counts.Routes++
		}
	}
	return counts, nil
}

// DeleteInboundRoute implements ports.InboxStore.
func (s *view) DeleteInboundRoute(ctx context.Context, orgID model.OrgID, domainID model.DomainID, id model.InboundRouteID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.inbox.routes[id]
	if !ok || r.OrgID != orgID || r.DomainID != domainID {
		return notFound("inbound route")
	}
	delete(s.inbox.routes, id)
	return nil
}
