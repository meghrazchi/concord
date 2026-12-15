package model

import "time"

// TrustTier is an organization's sending reputation tier (ADR-008).
type TrustTier string

// Trust tiers.
const (
	TrustProbation           TrustTier = "probation"
	TrustVerified            TrustTier = "verified"
	TrustEnterpriseDedicated TrustTier = "enterprise_dedicated"
	TrustSuspended           TrustTier = "suspended"
)

// Valid reports whether t is a known tier.
func (t TrustTier) Valid() bool {
	switch t {
	case TrustProbation, TrustVerified, TrustEnterpriseDedicated, TrustSuspended:
		return true
	default:
		return false
	}
}

// MaxPlanNameLen bounds a plan name.
const MaxPlanNameLen = 32

// Organization is a tenant.
type Organization struct {
	// ID is the organization ID.
	ID OrgID
	// Slug is a unique, URL-safe handle.
	Slug string
	// Name is the display name.
	Name string
	// TrustTier is the reputation tier.
	TrustTier TrustTier
	// DailySendQuota is the maximum number of recipients per day.
	DailySendQuota int
	// Plan names the plan whose limits govern the organization (ADR-027,
	// internal/core/plan). Empty for an organization created before plans
	// existed: it keeps DailySendQuota until staff assign a plan.
	Plan string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// TxBodyPurgeDays is how long transactional message bodies are kept, 0
	// to MaxBodyRetentionDays (DefaultTxBodyPurgeDays for a new
	// organization).
	TxBodyPurgeDays int
	// SuspendedAt is when platform staff suspended the organization; zero
	// while it is not.
	SuspendedAt time.Time
	// SuspensionCode is why it was suspended; empty while it is not.
	SuspensionCode SuspensionCode
	// TrustTierBeforeSuspension is the tier to return to when neither a
	// suspension nor a deletion request holds the organization any more;
	// empty while TrustTier is not suspended.
	TrustTierBeforeSuspension TrustTier
	// DeletedAt is when the owner asked for deletion; zero while no
	// deletion is pending. The data is purged DeletionGracePeriod later.
	DeletedAt time.Time
}

// DeletionGracePeriod is how long a deleted organization's data is kept
// before it is purged (docs/COMPLIANCE.md §3).
const DeletionGracePeriod = 30 * 24 * time.Hour

// Suspended reports whether platform staff suspended the organization.
func (o Organization) Suspended() bool { return !o.SuspendedAt.IsZero() }

// Deleted reports whether a deletion request is pending.
func (o Organization) Deleted() bool { return !o.DeletedAt.IsZero() }

// Locked reports whether the organization may do nothing: its credentials
// do not authenticate and policy refuses its mail. A suspension, a pending
// deletion and a hand-set suspended tier all lock it.
func (o Organization) Locked() bool {
	return o.TrustTier == TrustSuspended || o.Suspended() || o.Deleted()
}

// PurgeAfter is when a pending deletion's data may be purged; zero without
// a pending deletion.
func (o Organization) PurgeAfter() time.Time {
	if !o.Deleted() {
		return time.Time{}
	}
	return o.DeletedAt.Add(DeletionGracePeriod)
}

// SuspensionCode says why platform staff suspended an organization.
type SuspensionCode string

// Suspension codes.
const (
	// SuspendAbuse: spam, phishing or another breach of the acceptable use
	// policy.
	SuspendAbuse SuspensionCode = "abuse"
	// SuspendPayment: an unpaid invoice.
	SuspendPayment SuspensionCode = "payment"
	// SuspendLegal: a legal request or a legal hold.
	SuspendLegal SuspensionCode = "legal"
	// SuspendSecurity: a suspected compromise of the account.
	SuspendSecurity SuspensionCode = "security"
	// SuspendRequested: the customer asked for it.
	SuspendRequested SuspensionCode = "customer_request"
)

// Valid reports whether c is a known code.
func (c SuspensionCode) Valid() bool {
	switch c {
	case SuspendAbuse, SuspendPayment, SuspendLegal, SuspendSecurity, SuspendRequested:
		return true
	default:
		return false
	}
}

// MaxOrganizationNameLen bounds an organization name in characters.
const MaxOrganizationNameLen = 100

// OrganizationUpdate is a partial change of the settings an organization's
// owners may edit; nil fields keep their value.
type OrganizationUpdate struct {
	// Name is the display name.
	Name *string
	// TxBodyPurgeDays is the transactional body retention in days.
	TxBodyPurgeDays *int
}
