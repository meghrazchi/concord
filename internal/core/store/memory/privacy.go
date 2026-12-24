package memory

import (
	"context"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CreatePrivacyExport implements ports.PrivacyStore.
func (s *view) CreatePrivacyExport(ctx context.Context, orgID model.OrgID, export model.PrivacyExport) (model.PrivacyExport, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.PrivacyExport{}, err
	}
	if export.ID == "" || !sameTenant(orgID, export.OrgID) || !export.Subject.Valid() || export.Status != model.ExportPending {
		return model.PrivacyExport{}, model.Invalid("export", "a pending export of the tenant with a known subject is required")
	}
	if err := requireTime("created_at", export.CreatedAt); err != nil {
		return model.PrivacyExport{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return model.PrivacyExport{}, err
	}
	for id := range s.privacyExports {
		held := s.privacyExports[id]
		if held.OrgID == orgID && held.Status == model.ExportPending && held.Subject == export.Subject && held.SubjectUserID == export.SubjectUserID {
			return held, nil
		}
	}
	s.privacyExports[export.ID] = export
	return export, nil
}

// GetPrivacyExport implements ports.PrivacyStore.
func (s *view) GetPrivacyExport(ctx context.Context, orgID model.OrgID, id model.PrivacyExportID) (model.PrivacyExport, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.PrivacyExport{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	export, ok := s.privacyExports[id]
	if !ok || export.OrgID != orgID {
		return model.PrivacyExport{}, notFound("export")
	}
	return export, nil
}

// ListPrivacyExports implements ports.PrivacyStore.
func (s *view) ListPrivacyExports(ctx context.Context, orgID model.OrgID, visible model.ExportVisibility, page model.PageRequest) (model.Page[model.PrivacyExport], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.PrivacyExport]{}, err
	}
	s.mu.RLock()
	items := make([]model.PrivacyExport, 0)
	for id := range s.privacyExports {
		export := s.privacyExports[id]
		if export.OrgID == orgID && visible.Sees(export) {
			items = append(items, export)
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(e model.PrivacyExport) sortKey { return sortKey{e.CreatedAt, string(e.ID)} }, true, page)
}

// ClaimPrivacyExports implements ports.PrivacyStore.
func (s *view) ClaimPrivacyExports(ctx context.Context, now, leaseUntil time.Time, limit int) ([]model.PrivacyExport, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	due := make([]model.PrivacyExport, 0)
	for id := range s.privacyExports {
		export := s.privacyExports[id]
		building := export.Status == model.ExportPending
		expired := export.Status == model.ExportCompleted && export.Expired(now)
		if (building || expired) && !export.LeaseUntil.After(now) && s.scope(export.OrgID) == nil {
			due = append(due, export)
		}
	}
	slices.SortFunc(due, func(a, b model.PrivacyExport) int {
		return compareKeys(sortKey{a.LeaseUntil, string(a.ID)}, sortKey{b.LeaseUntil, string(b.ID)})
	})
	due = due[:min(limit, len(due))]
	for i := range due {
		due[i].Attempts++
		due[i].LeaseUntil = leaseUntil
		s.privacyExports[due[i].ID] = due[i]
	}
	return due, nil
}

// FinishPrivacyExport implements ports.PrivacyStore.
func (s *view) FinishPrivacyExport(ctx context.Context, orgID model.OrgID, export model.PrivacyExport) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.privacyExports[export.ID]
	if !ok || held.OrgID != orgID || held.Attempts != export.Attempts {
		return false, nil
	}
	held.Status, held.BlobKey, held.SizeBytes = export.Status, export.BlobKey, export.SizeBytes
	held.CompletedAt, held.ExpiresAt, held.FailureCode = export.CompletedAt, export.ExpiresAt, export.FailureCode
	held.LeaseUntil = export.LeaseUntil
	s.privacyExports[export.ID] = held
	return true, nil
}
