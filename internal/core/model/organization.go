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
	// CreatedAt is the creation time.
	CreatedAt time.Time
}
