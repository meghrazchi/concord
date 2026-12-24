package ports

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// PrivacyStore keeps the data export jobs (docs/COMPLIANCE.md section 2).
// The contract suite is porttest.RunPrivacyStoreSuite.
type PrivacyStore interface {
	// CreatePrivacyExport stores a pending export. While an export of the
	// same subject (and subject user) is pending, that one is returned and
	// nothing is stored. Errors: ErrNotFound when the organization does not
	// exist; ErrInvalid.
	CreatePrivacyExport(ctx context.Context, orgID model.OrgID, e model.PrivacyExport) (model.PrivacyExport, error)
	// GetPrivacyExport returns one export. Errors: ErrNotFound.
	GetPrivacyExport(ctx context.Context, orgID model.OrgID, id model.PrivacyExportID) (model.PrivacyExport, error)
	// ListPrivacyExports lists the organization's exports that visible
	// admits, newest first.
	ListPrivacyExports(ctx context.Context, orgID model.OrgID, visible model.ExportVisibility, page model.PageRequest) (model.Page[model.PrivacyExport], error)
	// ClaimPrivacyExports leases, across organizations, up to limit jobs
	// that are due: pending ones whose lease has passed, and completed ones
	// whose expiry has passed (their archive is to be deleted). Each claim
	// adds one attempt. Errors: ErrInvalid for limit <= 0.
	ClaimPrivacyExports(ctx context.Context, now, leaseUntil time.Time, limit int) ([]model.PrivacyExport, error)
	// FinishPrivacyExport writes the status, archive, times and failure code
	// of e, only while e.Attempts still matches the stored attempts. It
	// reports whether it wrote.
	FinishPrivacyExport(ctx context.Context, orgID model.OrgID, e model.PrivacyExport) (bool, error)
}
