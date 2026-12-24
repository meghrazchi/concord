package memory

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var _ ports.OrganizationPurgeStore = (*Store)(nil)

// organization returns the stored organization with its transactional body
// retention filled in. It must be called with s.mu held.
func (s *view) organization(id model.OrgID) (model.Organization, error) {
	org, ok := s.orgs[id]
	if !ok {
		return model.Organization{}, notFound("organization")
	}
	org.TxBodyPurgeDays = s.txDays(id)
	return org, nil
}

// UpdateOrganization implements ports.OrganizationStore.
func (s *view) UpdateOrganization(ctx context.Context, id model.OrgID, update model.OrganizationUpdate) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	if update.Name != nil {
		name := strings.TrimSpace(*update.Name)
		if name == "" || utf8.RuneCountInString(name) > model.MaxOrganizationNameLen {
			return model.Organization{}, model.Invalid("name", "must be 1 to 100 characters")
		}
	}
	if update.TxBodyPurgeDays != nil && !model.ValidTxBodyPurgeDays(*update.TxBodyPurgeDays) {
		return model.Organization{}, model.Invalid("tx_body_purge_days", "must be between 0 and 90")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	if update.Name != nil {
		org.Name = strings.TrimSpace(*update.Name)
		s.orgs[id] = org
	}
	if update.TxBodyPurgeDays != nil {
		org.TxBodyPurgeDays = *update.TxBodyPurgeDays
		s.txBodyPurgeDays[id] = *update.TxBodyPurgeDays
	}
	return org, nil
}

// lockTier marks the organization suspended, remembering the tier it had. It
// must be called with s.mu held.
func lockTier(org *model.Organization) {
	if org.TrustTier != model.TrustSuspended {
		org.TrustTierBeforeSuspension = org.TrustTier
		org.TrustTier = model.TrustSuspended
	}
}

// unlockTier returns the remembered tier once neither a suspension nor a
// deletion holds the organization.
func unlockTier(org *model.Organization) {
	if org.TrustTier != model.TrustSuspended || org.Suspended() || org.Deleted() {
		return
	}
	org.TrustTier = cmp.Or(org.TrustTierBeforeSuspension, model.TrustProbation)
	org.TrustTierBeforeSuspension = ""
}

// SuspendOrganization implements ports.OrganizationStore.
func (s *view) SuspendOrganization(ctx context.Context, id model.OrgID, code model.SuspensionCode, changedAt time.Time) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	if !code.Valid() {
		return model.Organization{}, model.Invalid("code", "unknown suspension code")
	}
	if err := requireTime("at", changedAt); err != nil {
		return model.Organization{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	lockTier(&org)
	if !org.Suspended() {
		org.SuspendedAt, org.SuspensionCode = changedAt, code
	}
	s.orgs[id] = org
	return org, nil
}

// ResumeOrganization implements ports.OrganizationStore.
func (s *view) ResumeOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	org.SuspendedAt, org.SuspensionCode = time.Time{}, ""
	unlockTier(&org)
	s.orgs[id] = org
	return org, nil
}

// MarkOrganizationDeleted implements ports.OrganizationStore.
func (s *view) MarkOrganizationDeleted(ctx context.Context, id model.OrgID, changedAt time.Time) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	if err := requireTime("at", changedAt); err != nil {
		return model.Organization{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	lockTier(&org)
	if !org.Deleted() {
		org.DeletedAt = changedAt
	}
	s.orgs[id] = org
	return org, nil
}

// RestoreOrganization implements ports.OrganizationStore.
func (s *view) RestoreOrganization(ctx context.Context, id model.OrgID) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	org.DeletedAt = time.Time{}
	unlockTier(&org)
	s.orgs[id] = org
	return org, nil
}

// ListPurgeableOrganizations implements ports.OrganizationPurgeStore.
func (s *view) ListPurgeableOrganizations(ctx context.Context, deletedBefore time.Time, limit int) ([]model.OrgID, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("deleted_before", deletedBefore); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	due := make([]model.Organization, 0)
	for id := range s.orgs {
		if org := s.orgs[id]; org.Deleted() && !org.DeletedAt.After(deletedBefore) && s.scope(id) == nil {
			due = append(due, org)
		}
	}
	slices.SortFunc(due, func(a, b model.Organization) int {
		return cmp.Or(a.DeletedAt.Compare(b.DeletedAt), cmp.Compare(a.ID, b.ID))
	})
	ids := make([]model.OrgID, 0, min(limit, len(due)))
	for i := range due[:min(limit, len(due))] {
		ids = append(ids, due[i].ID)
	}
	return ids, nil
}

// ListBodies implements ports.OrganizationPurgeStore.
func (s *view) ListBodies(ctx context.Context, id model.OrgID, limit int) ([]model.PurgeCandidate, error) {
	if err := s.begin(ctx, id); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	bodies := make([]model.PurgeCandidate, 0)
	for msgID := range s.messages {
		if m := s.messages[msgID]; m.OrgID == id && m.BlobKey != "" {
			bodies = append(bodies, model.PurgeCandidate{OrgID: id, MessageID: m.ID, Stream: m.Stream, BlobKey: m.BlobKey})
		}
	}
	slices.SortFunc(bodies, func(a, b model.PurgeCandidate) int { return cmp.Compare(a.MessageID, b.MessageID) })
	return bodies[:min(limit, len(bodies))], nil
}

// PurgeOrganization implements ports.OrganizationPurgeStore. It removes the
// organization from the tenant tables; console memberships live in the
// Identity store, which this driver keeps separately.
func (s *view) PurgeOrganization(ctx context.Context, id model.OrgID, deletedBefore time.Time) (bool, error) {
	if err := s.begin(ctx, id); err != nil {
		return false, err
	}
	if err := requireTime("deleted_before", deletedBefore); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, ok := s.orgs[id]
	if !ok || !org.Deleted() || org.DeletedAt.After(deletedBefore) {
		return false, nil
	}
	for domainID := range s.domains {
		if s.domains[domainID].OrgID == id {
			s.removeDomain(domainID)
		}
	}
	s.removeOrganizationRows(id)
	delete(s.orgs, id)
	delete(s.slugs, fold(org.Slug))
	delete(s.txBodyPurgeDays, id)
	if _, recorded := s.purgedOrgs[id]; !recorded {
		s.purgeSeq++
		s.purgedOrgs[id] = &purgeRecord{order: s.purgeSeq}
	}
	return true, nil
}

// purgeRecord is a row of purged_organizations: order is the purge
// sequence, done says the external data was reported removed.
type purgeRecord struct {
	order int
	done  bool
}

func clonePurgeRecords(records map[model.OrgID]*purgeRecord) map[model.OrgID]*purgeRecord {
	out := make(map[model.OrgID]*purgeRecord, len(records))
	for id, record := range records {
		copied := *record
		out[id] = &copied
	}
	return out
}

// ListPurgedOrganizations implements ports.OrganizationPurgeStore.
func (s *view) ListPurgedOrganizations(ctx context.Context, limit int) ([]model.OrgID, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	pending := make([]model.OrgID, 0)
	for id, record := range s.purgedOrgs {
		if !record.done && s.scope(id) == nil {
			pending = append(pending, id)
		}
	}
	slices.SortFunc(pending, func(a, b model.OrgID) int { return cmp.Compare(s.purgedOrgs[a].order, s.purgedOrgs[b].order) })
	return pending[:min(limit, ports.MaxOrganizationPurgeBatch, len(pending))], nil
}

// CompleteOrganizationCleanup implements ports.OrganizationPurgeStore.
func (s *view) CompleteOrganizationCleanup(ctx context.Context, id model.OrgID) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.purgedOrgs[id]
	if !ok || record.done || s.scope(id) != nil {
		return false, nil
	}
	record.done = true
	return true, nil
}

// deleteWhere deletes the entries of m for which match is true.
func deleteWhere[K comparable, V any](m map[K]V, match func(K, V) bool) {
	for key := range m {
		if match(key, m[key]) {
			delete(m, key)
		}
	}
}

// removeOrganizationRows deletes the rows of an organization that do not
// hang off one of its domains. The audit log stays (it outlives the
// organization). It must be called with s.mu held.
func (s *view) removeOrganizationRows(id model.OrgID) {
	deleteWhere(s.creds, func(_ model.CredentialID, c model.Credential) bool {
		if c.OrgID != id {
			return false
		}
		delete(s.keyIDs, c.KeyID)
		return true
	})
	deleteWhere(s.suppressions, func(_ model.SuppressionID, sup model.Suppression) bool {
		if sup.OrgID != id {
			return false
		}
		delete(s.supIndex, supKey{org: id, email: fold(sup.Email), stream: sup.Stream})
		return true
	})
	deleteWhere(s.messages, func(msgID model.MessageID, m model.Message) bool {
		if m.OrgID != id {
			return false
		}
		delete(s.events, msgID)
		delete(s.outbox, msgID)
		return true
	})
	deleteWhere(s.idem, func(key idemKey, _ model.IdempotencyRecord) bool { return key.org == id })
	deleteWhere(s.whEndpoints, func(_ model.WebhookEndpointID, e model.WebhookEndpoint) bool { return e.OrgID == id })
	deleteWhere(s.whDeliveries, func(_ model.WebhookDeliveryID, d model.WebhookDelivery) bool { return d.OrgID == id })
	s.templates.removeOrganization(id)
	s.billing.removeOrganization(id)
	deleteWhere(s.privacyExports, func(_ model.PrivacyExportID, e model.PrivacyExport) bool { return e.OrgID == id })
	s.settings.removeOrganization(id)
	s.claims.removeOrganization(id)
	deleteWhere(s.usage, func(key usageKey, _ model.UsageCounters) bool { return key.org == id })
	deleteWhere(s.feedback, func(_ model.UUID, e *feedbackEntry) bool { return e.org == id })
	deleteWhere(s.feedbackKeys, func(key feedbackKey, _ model.UUID) bool { return key.org == id })
	s.removeOrganizationSchedules(id)
	s.removeOrganizationCampaigns(id)
	s.removeOrganizationContacts(id)
}

// removeDomain deletes a domain and every row that hangs off it, like the
// foreign keys with ON DELETE CASCADE do. It must be called with s.mu held.
func (s *view) removeDomain(id model.DomainID) {
	domain := s.domains[id]
	delete(s.domainNames, fold(domain.Name))
	delete(s.domains, id)
	delete(s.dnsChecks, id)
	delete(s.dkimKeys, id)
	delete(s.dnsConns, id)
	delete(s.dnsLeases, id)
	deleteWhere(s.certificates, func(_ string, c model.Certificate) bool { return c.DomainID == id })
	deleteWhere(s.feedback, func(_ model.UUID, e *feedbackEntry) bool { return e.report.DomainID == id })
	deleteWhere(s.feedbackKeys, func(key feedbackKey, _ model.UUID) bool { return key.domain == id })
	s.removeDomainInbox(id)
	s.removeDomainSchedules(id)
	s.removeDomainCampaigns(id)
}

// removeDomainInbox deletes the inbox rows of a domain.
func (s *view) removeDomainInbox(id model.DomainID) {
	in := s.inbox
	delete(in.inboundSettings, id)
	deleteWhere(in.addresses, func(key addrKey, _ struct{}) bool { return key.domain == id })
	deleteWhere(in.aliases, func(_ model.AliasID, a model.Alias) bool { return a.DomainID == id })
	deleteWhere(in.routes, func(_ model.InboundRouteID, r model.InboundRoute) bool { return r.DomainID == id })
	deleteWhere(in.dataRequests, func(_ model.MailboxDataRequestID, r model.MailboxDataRequest) bool {
		return r.DomainID == id
	})
	gone := map[model.MailboxID]bool{}
	deleteWhere(in.mailboxes, func(mailboxID model.MailboxID, m model.Mailbox) bool {
		if m.DomainID != id {
			return false
		}
		gone[mailboxID] = true
		return true
	})
	deleteWhere(in.appPasswords, func(_ model.AppPasswordID, p model.AppPassword) bool { return gone[p.MailboxID] })
	deleteWhere(in.shares, func(key shareKey, _ model.MailboxShare) bool { return gone[key.mailbox] || gone[key.grantee] })
}

// SetOrganizationPlan implements ports.OrganizationStore.
func (s *view) SetOrganizationPlan(ctx context.Context, id model.OrgID, plan string) (model.Organization, error) {
	if err := s.begin(ctx, id); err != nil {
		return model.Organization{}, err
	}
	if plan == "" || len(plan) > model.MaxPlanNameLen {
		return model.Organization{}, model.Invalid("plan", "must be 1 to 32 characters")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	org, err := s.organization(id)
	if err != nil {
		return model.Organization{}, err
	}
	org.Plan = plan
	s.orgs[id] = org
	return org, nil
}
