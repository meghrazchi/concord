package settings

import (
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
)

// Keys of the registered settings. The policy gates read the first two.
const (
	// KeyDailyQuota is the recipients an organization may send to per UTC
	// day across all streams (policy gate daily_quota).
	KeyDailyQuota = "sending.daily_quota"
	// KeyMCPHourlyBudget is the recipients one MCP credential may send to
	// per hour (policy gate mcp_budget).
	KeyMCPHourlyBudget = "sending.mcp_hourly_budget"
	// KeyMailboxCount is the number of mailboxes. Reported by the plan
	// limits; no gate enforces it yet.
	KeyMailboxCount = "mailboxes.max_count"
	// KeyMailboxStorageBytes is the mailbox storage in bytes. Reported by
	// the plan limits; no gate enforces it yet.
	KeyMailboxStorageBytes = "mailboxes.storage_bytes"
	// KeyBodyRetentionMaxDays bounds the transactional body retention.
	// Reported by the plan limits; the organization's own retention column
	// is not read through the catalog yet.
	KeyBodyRetentionMaxDays = "retention.max_body_days"
	// KeyInheritParentOwnership lets an organization add a subdomain of a
	// verified domain of its own without a new ownership token (docs/DNS.md,
	// "Domain claiming"). It is registered at organization scope: the domain
	// scope of ADR-032 is not built, so the choice is per organization, not
	// per domain.
	KeyInheritParentOwnership = "domains.inherit_parent_ownership"
	// KeyMFARequired is whether the organization requires a second factor of
	// its members (default true, applied to every organization). A member
	// without one reaches nothing of the organization until they enroll one.
	KeyMFARequired = "security.mfa_required"
	// KeySSORequired is whether members other than owners must sign in
	// through the organization's identity provider.
	KeySSORequired = "security.sso_required"
	// KeyIPAllowlist is the addresses console sessions and API keys of the
	// organization may come from ("any" restricts nothing).
	KeyIPAllowlist = "security.ip_allowlist"
	// KeyPaymentGraceDays is how many days an organization keeps sending
	// after a payment failed, before the core moves it to the restricted
	// plan (ADR-027 addendum 2026-12-16).
	KeyPaymentGraceDays = "billing.payment_grace_days"
	// KeyPaymentMethods are the payment methods the organization may pay
	// with. The platform value is the default, a plan narrows or widens it,
	// and staff override it for one organization (ADR-027 addendum
	// 2026-12-16, payment methods).
	KeyPaymentMethods = "billing.payment_methods"
	// KeyMaxGiftCreditPerGrant caps one gift credit staff grant, in the
	// smallest currency unit, so a typo cannot grant a large amount (ADR-027
	// addendum 2026-12-16, credits and gift credits). Only staff read it.
	KeyMaxGiftCreditPerGrant = "billing.max_gift_credit_per_grant"
	// KeyCreditPurchaseMin and KeyCreditPurchaseMax bound one credit
	// purchase, in the smallest currency unit. Credits are bought at one
	// credit per smallest currency unit until the pricing decision (PLAN.md
	// risk 6) sets a price per credit.
	KeyCreditPurchaseMin = "billing.credit_purchase_min"
	KeyCreditPurchaseMax = "billing.credit_purchase_max"
)

// Defaults and bounds of the credit settings, in the smallest currency unit
// (cents).
const (
	DefaultMaxGiftCreditPerGrant = 50_000
	MaxMaxGiftCreditPerGrant     = 100_000_000
	DefaultCreditPurchaseMin     = 1_000
	DefaultCreditPurchaseMax     = 100_000
	MaxCreditPurchase            = 10_000_000
)

// Bounds of KeyPaymentGraceDays, in days.
const (
	MinPaymentGraceDays     = 0
	MaxPaymentGraceDays     = 90
	DefaultPaymentGraceDays = 7
)

// Registry is an immutable set of settings, ordered by key.
type Registry struct {
	byKey map[string]*Setting
	keys  []string
}

// NewRegistry validates settings and returns the registry. Every setting
// must have a default, a range and its permissions, and keys are unique;
// the errors of all invalid settings are joined.
func NewRegistry(settings ...Setting) (*Registry, error) {
	registry := &Registry{byKey: make(map[string]*Setting, len(settings))}
	var errs []error
	for i := range settings {
		setting := settings[i]
		if err := setting.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, dup := registry.byKey[setting.Key]; dup {
			errs = append(errs, fmt.Errorf("settings: %q is registered twice", setting.Key))
			continue
		}
		registry.byKey[setting.Key] = &setting
		registry.keys = append(registry.keys, setting.Key)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	sort.Strings(registry.keys)
	return registry, nil
}

// Lookup returns the setting registered under key.
func (r *Registry) Lookup(key string) (*Setting, bool) {
	setting, ok := r.byKey[key]
	return setting, ok
}

// Keys returns every registered key, sorted.
func (r *Registry) Keys() []string { return slices.Clone(r.keys) }

// All returns every setting, ordered by key.
func (r *Registry) All() []*Setting {
	out := make([]*Setting, len(r.keys))
	for i, key := range r.keys {
		out[i] = r.byKey[key]
	}
	return out
}

// Default returns the registry of the Mail Core: the per-tenant limits of
// plans.yaml that the quota and MCP budget gates enforce, and the other
// plan limits that are reported.
func Default() (*Registry, error) {
	staff := []StaffRole{StaffAdmin}
	return NewRegistry(
		Setting{
			Key: KeyDailyQuota, Category: "sending", Type: TypeInt, Default: int64(1000), Min: int64(1), Max: int64(100_000_000),
			Description: "Recipients the organization may send to per UTC day, across all streams.",
			Scope:       ScopeOrganization, PlanLimit: func(l plan.Limits) int64 { return int64(l.DailySends) },
			Unplanned:  func(org model.Organization) (int64, bool) { return int64(org.DailySendQuota), org.DailySendQuota > 0 },
			StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
		},
		Setting{
			Key: KeyMCPHourlyBudget, Category: "sending", Type: TypeInt, Default: int64(50), Min: int64(1), Max: int64(1_000_000),
			Description: "Recipients one MCP credential (an AI agent) may send to per hour.",
			Scope:       ScopeOrganization, PlanLimit: func(l plan.Limits) int64 { return int64(l.MCPHourlyBudget) },
			StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
		},
		Setting{
			Key: KeyInheritParentOwnership, Category: "domains", Type: TypeBool, Default: true,
			Description: "Whether a subdomain of a verified domain of the organization needs no ownership token of its own while the parent stays verified.",
			Scope:       ScopeOrganization, StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
		},
		Setting{
			Key: KeyMailboxCount, Category: "mailboxes", Type: TypeInt, Default: int64(1), Min: int64(1), Max: int64(100_000),
			Description: "Mailboxes the plan includes (reported; no gate enforces it yet).",
			Scope:       ScopePlan, PlanLimit: func(l plan.Limits) int64 { return int64(l.Mailboxes) }, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyMailboxStorageBytes, Category: "mailboxes", Type: TypeInt, Default: int64(1 << 30), Min: int64(1 << 20), Max: int64(1 << 50),
			Description: "Mailbox storage in bytes the plan includes (reported; no gate enforces it yet).",
			Scope:       ScopePlan, PlanLimit: func(l plan.Limits) int64 { return l.StorageBytes }, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyBodyRetentionMaxDays, Category: "retention", Type: TypeInt, Default: int64(30), Min: int64(0), Max: int64(model.MaxBodyRetentionDays),
			Description: "Longest transactional body retention, in days, the plan allows (reported; the hard ceiling of 90 days stays).",
			Scope:       ScopePlan, PlanLimit: func(l plan.Limits) int64 { return int64(l.MaxBodyRetentionDays) }, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyPaymentGraceDays, Category: "billing", Type: TypeInt, Default: int64(DefaultPaymentGraceDays),
			Min: int64(MinPaymentGraceDays), Max: int64(MaxPaymentGraceDays),
			Description: "Days an organization keeps sending after a payment failed, before it moves to the restricted plan. Zero restricts at once; no data is deleted.",
			Scope:       ScopePlatform, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyPaymentMethods, Category: "billing", Type: TypeEnumList, Default: []string{model.PaymentMethodCard},
			Allowed:     model.PaymentMethods(),
			Description: "Payment methods the organization may pay with: card, sepa_debit, us_bank_account, bank_transfer, paypal and invoice (net terms). Staff can override it for one organization; the organization cannot change it.",
			Scope:       ScopePlan, PlanList: func(p plan.Plan) []string { return p.PaymentMethods }, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyMaxGiftCreditPerGrant, Category: "billing", Type: TypeInt, Default: int64(DefaultMaxGiftCreditPerGrant),
			Min: int64(1), Max: int64(MaxMaxGiftCreditPerGrant),
			Description: "Largest gift credit one staff grant may add, in the smallest currency unit (cents). A larger grant is refused with CREDIT_GRANT_TOO_LARGE.",
			Scope:       ScopePlatform, StaffRoles: staff, VisibleToOrg: false,
		},
		Setting{
			Key: KeyCreditPurchaseMin, Category: "billing", Type: TypeInt, Default: int64(DefaultCreditPurchaseMin),
			Min: int64(1), Max: int64(MaxCreditPurchase),
			Description: "Smallest credit purchase, in the smallest currency unit (cents); one credit costs one unit until pricing is decided.",
			Scope:       ScopePlatform, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyCreditPurchaseMax, Category: "billing", Type: TypeInt, Default: int64(DefaultCreditPurchaseMax),
			Min: int64(1), Max: int64(MaxCreditPurchase),
			Description: "Largest credit purchase, in the smallest currency unit (cents), in one checkout.",
			Scope:       ScopePlatform, StaffRoles: staff, VisibleToOrg: true,
		},
		Setting{
			Key: KeyMFARequired, Category: "security", Type: TypeBool, Default: true,
			Description: "Members must use a second factor: a member without one can only enroll one.",
			Scope:       ScopeOrganization, StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
		},
		Setting{
			Key: KeySSORequired, Category: "security", Type: TypeBool, Default: false,
			Description: "Members other than owners must sign in through the organization's identity provider.",
			Scope:       ScopeOrganization, StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
		},
		Setting{
			Key: KeyIPAllowlist, Category: "security", Type: TypeString, Default: model.AnyNetwork, MaxLen: model.MaxSettingValueLen,
			Description: "IP addresses and CIDR prefixes, comma-separated, that console sessions and API keys may come from; \"any\" allows every address.",
			Scope:       ScopeOrganization, StaffRoles: staff, OrgRoles: []model.Role{model.RoleOwner, model.RoleAdmin}, VisibleToOrg: true, Sensitive: true,
			Normalize: normalizeNetworks, Guard: keepsTheCallerAllowed,
		},
	)
}
