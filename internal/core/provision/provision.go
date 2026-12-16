package provision

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// NewOrganizationInput identifies a new organization and its creator.
type NewOrganizationInput struct {
	// ID is the new organization's ID.
	ID model.OrgID
	// Slug and Name are validated by the caller.
	Slug, Name string
	// Creator becomes the organization's owner.
	Creator model.UserID
	// Now is the creation time.
	Now time.Time
}

// NewOrganization returns the organization and the owner membership of a
// signup: the default plan of plans (none when plans is nil, an organization
// that keeps its own quota), the probation trust tier, and the creator as
// owner. The store creates both in one transaction, so an organization
// never exists without its owner.
func NewOrganization(plans *plan.Catalog, in NewOrganizationInput) (model.Organization, model.Membership) {
	org := model.Organization{
		ID: in.ID, Slug: in.Slug, Name: in.Name, TrustTier: model.TrustProbation, CreatedAt: in.Now,
	}
	if plans != nil {
		org.Plan = plans.DefaultName()
	}
	owner := model.Membership{OrgID: in.ID, UserID: in.Creator, Role: model.RoleOwner, CreatedAt: in.Now}
	return org, owner
}

// Limits resolves catalog settings (implemented by *settings.Service).
type Limits interface {
	Effective(ctx context.Context, org model.Organization, key string) (settings.Effective, error)
}

// MailboxLimits are the mailbox settings of one organization.
type MailboxLimits struct {
	// Enforced is false for an organization without a plan: it keeps what it
	// had before plans existed (no mailbox limit, the platform's default
	// quota), until staff assign a plan (ADR-027).
	Enforced bool
	// MaxCount is mailboxes.max_count.
	MaxCount int
	// StorageBytes is mailboxes.storage_bytes.
	StorageBytes int64
}

// ResolveMailboxLimits reads mailboxes.max_count and mailboxes.storage_bytes
// for org. Errors: those of limits.
func ResolveMailboxLimits(ctx context.Context, limits Limits, org model.Organization) (MailboxLimits, error) {
	count, err := limits.Effective(ctx, org, settings.KeyMailboxCount)
	if err != nil {
		return MailboxLimits{}, fmt.Errorf("provision: %w", err)
	}
	storage, err := limits.Effective(ctx, org, settings.KeyMailboxStorageBytes)
	if err != nil {
		return MailboxLimits{}, fmt.Errorf("provision: %w", err)
	}
	maxCount, err := count.Int(0, math.MaxInt32)
	if err != nil {
		return MailboxLimits{}, fmt.Errorf("provision: %s: %w", settings.KeyMailboxCount, err)
	}
	storageBytes, err := storage.Int64()
	if err != nil {
		return MailboxLimits{}, fmt.Errorf("provision: %s: %w", settings.KeyMailboxStorageBytes, err)
	}
	return MailboxLimits{
		Enforced: count.PlanName != "" || count.Source != settings.SourceDefault,
		MaxCount: maxCount, StorageBytes: storageBytes,
	}, nil
}

// DefaultQuota is the quota of a mailbox created without one: the plan's
// storage, kept inside the bounds every mailbox obeys. Without a plan it is
// the platform default.
func (l MailboxLimits) DefaultQuota() int64 {
	if !l.Enforced {
		return model.DefaultMailboxQuota
	}
	return min(max(l.StorageBytes, model.MinMailboxQuota), model.MaxMailboxQuota)
}

// CheckMailboxCount refuses a new mailbox when the organization already has
// MaxCount of them (QUOTA_EXCEEDED, like the app password limit).
func (l MailboxLimits) CheckMailboxCount(existing int) error {
	if !l.Enforced || existing < l.MaxCount {
		return nil
	}
	return &model.RejectionError{
		Reason:   reason.QuotaExceeded,
		Message:  fmt.Sprintf("the organization has %d mailboxes, the most its plan allows; delete one or change the plan", existing),
		Metadata: map[string]string{"key": settings.KeyMailboxCount, "limit": strconv.Itoa(l.MaxCount)},
	}
}
