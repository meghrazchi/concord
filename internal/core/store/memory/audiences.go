package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// audience must be called with s.mu held.
func (s *view) audience(orgID model.OrgID, id model.AudienceID) (model.Audience, error) {
	a, ok := s.audiences[id]
	if !ok || a.OrgID != orgID {
		return model.Audience{}, notFound("audience")
	}
	return a, nil
}

// CreateAudience implements ports.ContactStore.
func (s *view) CreateAudience(ctx context.Context, orgID model.OrgID, audience model.Audience) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if audience.ID == "" || audience.OrgID != orgID || audience.CreatedAt.IsZero() || audience.UpdatedAt.IsZero() {
		return model.Invalid("audience", "id, organization and times are required")
	}
	if err := audience.Validate(); err != nil {
		return err //nolint:wrapcheck // audience model validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	if _, exists := s.audiences[audience.ID]; exists {
		return conflict("audience id")
	}
	if _, exists := s.audienceNames[audienceNameKey{orgID, audience.Name}]; exists {
		return conflict("audience name")
	}
	s.audiences[audience.ID] = audience
	s.audienceNames[audienceNameKey{orgID, audience.Name}] = audience.ID
	return nil
}

// UpdateAudience implements ports.ContactStore.
func (s *view) UpdateAudience(ctx context.Context, orgID model.OrgID, audience model.Audience) (model.Audience, error) {
	if err := s.live(ctx); err != nil {
		return model.Audience{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Audience{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.audience(orgID, audience.ID)
	if err != nil {
		return model.Audience{}, err
	}
	if audience.Kind != stored.Kind {
		return model.Audience{}, model.Invalid("kind", "the kind of an audience cannot change")
	}
	if audience.UpdatedAt.IsZero() {
		return model.Audience{}, model.Invalid("audience", "audience time is required")
	}
	updated := stored
	updated.Name, updated.Filter, updated.UpdatedAt = audience.Name, audience.Filter, audience.UpdatedAt
	if err := updated.Validate(); err != nil {
		return model.Audience{}, err //nolint:wrapcheck // audience model validation error
	}
	if holder, taken := s.audienceNames[audienceNameKey{orgID, updated.Name}]; taken && holder != updated.ID {
		return model.Audience{}, conflict("audience name")
	}
	delete(s.audienceNames, audienceNameKey{orgID, stored.Name})
	s.audienceNames[audienceNameKey{orgID, updated.Name}] = updated.ID
	s.audiences[updated.ID] = updated
	return updated, nil
}

// GetAudience implements ports.ContactStore.
func (s *view) GetAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) (model.Audience, error) {
	if err := s.live(ctx); err != nil {
		return model.Audience{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Audience{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.audience(orgID, id)
}

// ListAudiences implements ports.ContactStore.
func (s *view) ListAudiences(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Audience], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Audience]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Audience]{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var items []model.Audience
	for id := range s.audiences {
		if a := s.audiences[id]; a.OrgID == orgID {
			items = append(items, a)
		}
	}
	return paginate(items, func(a model.Audience) sortKey { return sortKey{a.CreatedAt, string(a.ID)} }, true, page)
}

// DeleteAudience implements ports.ContactStore.
func (s *view) DeleteAudience(ctx context.Context, orgID model.OrgID, id model.AudienceID) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.audience(orgID, id)
	if err != nil {
		return err
	}
	delete(s.audiences, id)
	delete(s.audienceNames, audienceNameKey{orgID, a.Name})
	delete(s.members, id)
	s.clearAudienceCampaigns(id)
	return nil
}

// checkMemberBatch validates the contact list of an add or a remove.
func checkMemberBatch(contacts []model.ContactID) error {
	if len(contacts) == 0 || len(contacts) > model.MaxAudienceMembersPerCall {
		return model.Invalid("contacts", "between 1 and the per-call limit contacts are required")
	}
	return nil
}

// AddAudienceMembers implements ports.ContactStore.
func (s *view) AddAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID, addedAt time.Time) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if err := s.scope(orgID); err != nil {
		return 0, err
	}
	if err := checkMemberBatch(contacts); err != nil {
		return 0, err
	}
	if addedAt.IsZero() {
		return 0, model.Invalid("addedAt", "must be set")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.audience(orgID, id)
	if err != nil {
		return 0, err
	}
	if a.Kind != model.AudienceStatic {
		return 0, model.Invalid("audience", "only a static audience has members")
	}
	for _, contactID := range contacts {
		if _, err := s.contact(orgID, contactID); err != nil {
			return 0, err
		}
	}
	set := s.members[id]
	if set == nil {
		set = map[model.ContactID]time.Time{}
		s.members[id] = set
	}
	added := 0
	for _, contactID := range slices.Compact(slices.Sorted(slices.Values(contacts))) {
		if _, exists := set[contactID]; !exists {
			set[contactID] = addedAt
			added++
		}
	}
	return added, nil
}

// RemoveAudienceMembers implements ports.ContactStore.
func (s *view) RemoveAudienceMembers(ctx context.Context, orgID model.OrgID, id model.AudienceID, contacts []model.ContactID) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if err := s.scope(orgID); err != nil {
		return 0, err
	}
	if err := checkMemberBatch(contacts); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.audience(orgID, id); err != nil {
		return 0, err
	}
	removed := 0
	for _, contactID := range slices.Compact(slices.Sorted(slices.Values(contacts))) {
		if _, member := s.members[id][contactID]; member {
			delete(s.members[id], contactID)
			removed++
		}
	}
	return removed, nil
}

// CreateImportJob implements ports.ContactStore.
func (s *view) CreateImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if job.ID == "" || job.OrgID != orgID || job.CreatedAt.IsZero() || job.BlobKey == "" || !job.Provenance.Valid() || job.SizeBytes < 0 {
		return model.Invalid("import", "id, organization, provenance, blob key, size and time are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	if _, exists := s.importJobs[job.ID]; exists {
		return conflict("import id")
	}
	job.Status, job.Attempts, job.LeaseUntil = model.ImportQueued, 0, job.CreatedAt
	s.importJobs[job.ID] = cloneImportJob(job)
	return nil
}

// importJob must be called with s.mu held.
func (s *view) importJob(orgID model.OrgID, id model.ImportJobID) (model.ImportJob, error) {
	j, ok := s.importJobs[id]
	if !ok || j.OrgID != orgID {
		return model.ImportJob{}, notFound("import")
	}
	return j, nil
}

// GetImportJob implements ports.ContactStore.
func (s *view) GetImportJob(ctx context.Context, orgID model.OrgID, id model.ImportJobID) (model.ImportJob, error) {
	if err := s.live(ctx); err != nil {
		return model.ImportJob{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.ImportJob{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, err := s.importJob(orgID, id)
	return cloneImportJob(j), err
}

// ClaimImportJobs implements ports.ContactStore.
func (s *view) ClaimImportJobs(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.ImportJob, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []model.ImportJob
	for id := range s.importJobs {
		j := s.importJobs[id]
		if (j.Status == model.ImportQueued || j.Status == model.ImportRunning) && !j.LeaseUntil.After(now) &&
			(s.tenant == "" || j.OrgID == s.tenant) {
			due = append(due, j)
		}
	}
	slices.SortFunc(due, func(a, b model.ImportJob) int {
		return compareKeys(sortKey{a.LeaseUntil, string(a.ID)}, sortKey{b.LeaseUntil, string(b.ID)})
	})
	if len(due) > limit {
		due = due[:limit]
	}
	for i := range due {
		due[i].Attempts++
		due[i].Status = model.ImportRunning
		due[i].LeaseUntil = now.Add(lease)
		if due[i].StartedAt.IsZero() {
			due[i].StartedAt = now
		}
		s.importJobs[due[i].ID] = cloneImportJob(due[i])
		due[i] = cloneImportJob(due[i])
	}
	return due, nil
}

// SaveImportJob implements ports.ContactStore.
func (s *view) SaveImportJob(ctx context.Context, orgID model.OrgID, job model.ImportJob) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	if !job.Status.Valid() {
		return model.Invalid("status", "unknown import status")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, err := s.importJob(orgID, job.ID)
	if err != nil {
		return err
	}
	if stored.Attempts != job.Attempts || stored.Status.Done() {
		return notFound("import claim")
	}
	stored.Status, stored.LeaseUntil, stored.TotalRows = job.Status, job.LeaseUntil, job.TotalRows
	stored.Created, stored.Updated, stored.Duplicates = job.Created, job.Updated, job.Duplicates
	stored.Invalid, stored.Suppressed = job.Invalid, job.Suppressed
	stored.Errors, stored.FailureCode, stored.FinishedAt = slices.Clone(job.Errors), job.FailureCode, job.FinishedAt
	s.importJobs[job.ID] = stored
	return nil
}
