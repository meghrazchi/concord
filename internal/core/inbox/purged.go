package inbox

import (
	"context"
	"fmt"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// maxPurgedOrganizationsPerCall bounds ListPurgedOrganizations; the rest
// comes on later passes.
const maxPurgedOrganizationsPerCall = 50

// ListPurgedOrganizations lists the purged organizations whose external data
// (search documents, inbound attachments, mailbox exports) concord-inbox has
// not reported removed, oldest purge first. The core keeps no other trace of
// such an organization, so this is how the inbox learns that one is gone. The
// caller is the inbox service principal (checked by the RPC layer).
func (s *Service) ListPurgedOrganizations(ctx context.Context) ([]model.OrgID, error) {
	ids, err := s.d.OrganizationPurge.ListPurgedOrganizations(ctx, maxPurgedOrganizationsPerCall)
	if err != nil {
		return nil, fmt.Errorf("inbox: list purged organizations: %w", err)
	}
	return ids, nil
}

// CompleteOrganizationCleanup records that the external data of a purged
// organization is removed. It reports false for a repeat and for an
// organization that was never purged, so a retry is safe. Errors:
// ErrInvalid for a malformed organization ID.
func (s *Service) CompleteOrganizationCleanup(ctx context.Context, rawOrgID string) (bool, error) {
	orgID, err := model.ParseOrgID(strings.TrimSpace(rawOrgID))
	if err != nil {
		return false, fmt.Errorf("inbox: %w", err)
	}
	completed, err := s.d.OrganizationPurge.CompleteOrganizationCleanup(ctx, orgID)
	if err != nil {
		return false, fmt.Errorf("inbox: complete organization cleanup: %w", err)
	}
	return completed, nil
}
