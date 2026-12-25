package model

import "slices"

// Scope is a permission granted to a credential (docs/MCP_AND_TOOLS.md §3,
// docs/API.md §1).
type Scope string

// Scopes. The first group comes from the documented tool catalog and API
// guide; the management scopes guard the v0.1 RPCs that change tenant state.
const (
	ScopeMailSearch      Scope = "mail:search"
	ScopeMailRead        Scope = "mail:read"
	ScopeMailDraft       Scope = "mail:draft"
	ScopeSendTx          Scope = "send:tx"
	ScopeSendMkt         Scope = "send:mkt"
	ScopeSendRead        Scope = "send:read"
	ScopeTemplateWrite   Scope = "template:write"
	ScopeTemplateRead    Scope = "template:read"
	ScopeDNSRead         Scope = "dns:read"
	ScopeAnalyticsRead   Scope = "analytics:read"
	ScopeSuppressionRead Scope = "suppression:read"
	ScopeCampaignDraft   Scope = "campaign:draft"

	// ScopeDNSWrite allows creating and verifying domains.
	ScopeDNSWrite Scope = "dns:write"
	// ScopeSuppressionWrite allows adding and removing suppressions.
	ScopeSuppressionWrite Scope = "suppression:write"
	// ScopeCredentialWrite allows creating, listing and revoking credentials.
	ScopeCredentialWrite Scope = "credential:write" //nolint:gosec // G101: a scope name, not a credential
	// ScopeAuditWrite allows adapters to record audit events for the principal.
	ScopeAuditWrite Scope = "audit:write"
	// ScopeWebhookRead allows listing webhook endpoints and deliveries.
	ScopeWebhookRead Scope = "webhook:read"
	// ScopeWebhookWrite allows creating and deleting webhook endpoints and
	// replaying deliveries.
	ScopeWebhookWrite Scope = "webhook:write"
	// ScopeMemberRead allows listing the organization's members and
	// invitations.
	ScopeMemberRead Scope = "member:read"
	// ScopeMemberWrite allows inviting members, changing their roles and
	// removing them (owners stay protected: see Role.CanManage).
	ScopeMemberWrite Scope = "member:write"
	// ScopeOrgWrite allows changing the organization's name and settings.
	// Deleting the organization needs it and the owner role.
	ScopeOrgWrite Scope = "org:write"
	// ScopeUsageRead allows reading the organization's metered usage.
	ScopeUsageRead Scope = "usage:read"
	// ScopeInboxRead allows reading a domain's inbound settings, mailboxes,
	// aliases and inbound routes.
	ScopeInboxRead Scope = "inbox:read"
	// ScopeInboxWrite allows enabling inbound mail and creating, changing
	// and deleting mailboxes, aliases and inbound routes.
	ScopeInboxWrite Scope = "inbox:write"
	// ScopeInboxCredential allows creating and revoking mailbox app
	// passwords, the credentials of IMAP, POP3 and SMTP mail clients. It is
	// separate from inbox:write because an app password opens the mailbox's
	// mail, which inbox:write alone never can.
	ScopeInboxCredential Scope = "inbox:credential" //nolint:gosec // G101: a scope name, not a credential
	// ScopeContactRead allows reading contacts, audiences and import jobs.
	ScopeContactRead Scope = "contact:read"
	// ScopeContactWrite allows creating, changing and deleting contacts and
	// audiences, recording consent and importing contacts.
	ScopeContactWrite Scope = "contact:write"
	// ScopeCampaignRead allows reading campaigns and their progress.
	ScopeCampaignRead Scope = "campaign:read"
	// ScopeCampaignWrite allows creating and editing campaign drafts, and
	// (with send:mkt, which sends) scheduling, pausing, resuming and
	// canceling them. ScopeCampaignDraft, the scope of the agent tool, is
	// enough to create and edit drafts only.
	ScopeCampaignWrite Scope = "campaign:write"
	// ScopeSettingsRead allows reading the settings catalog's effective
	// values the organization may see (ADR-032).
	ScopeSettingsRead Scope = "settings:read"
	// ScopeSettingsWrite allows changing the organization's own values of
	// the settings the catalog lets organizations change. A staff override
	// is not reachable with it.
	ScopeSettingsWrite Scope = "settings:write"
	// ScopeBillingWrite allows opening the hosted billing pages: the checkout
	// that subscribes to or changes a plan, and the customer portal that
	// manages saved payment methods and invoices (ADR-027 addendum
	// 2026-12-16). It reaches no card data and no tool: opening a payment
	// page is a decision of a person, so it is not an OAuth scope.
	ScopeBillingWrite Scope = "billing:write"
	// ScopeCreditsRead allows reading the credit balance and ledger of the
	// organization (ADR-027 addendum 2026-12-16, credits and gift credits).
	// There is no write scope: an organization never writes credits.
	ScopeCreditsRead Scope = "credits:read"
	// ScopeAuditRead allows reading the organization's audit log.
	ScopeAuditRead Scope = "audit:read"
	// ScopePrivacyExport allows requesting and downloading an export of the
	// organization's data. It is not an OAuth scope: an export of everything
	// is a decision of a person or of a key the organization made for it.
	ScopePrivacyExport Scope = "privacy:export"
)

var allScopes = []Scope{
	ScopeMailSearch, ScopeMailRead, ScopeMailDraft, ScopeSendTx, ScopeSendMkt, ScopeSendRead,
	ScopeTemplateWrite, ScopeTemplateRead, ScopeDNSRead, ScopeAnalyticsRead, ScopeSuppressionRead, ScopeCampaignDraft,
	ScopeDNSWrite, ScopeSuppressionWrite, ScopeCredentialWrite, ScopeAuditWrite,
	ScopeWebhookRead, ScopeWebhookWrite, ScopeMemberRead, ScopeMemberWrite, ScopeOrgWrite, ScopeUsageRead,
	ScopeInboxRead, ScopeInboxWrite, ScopeInboxCredential, ScopeContactRead, ScopeContactWrite,
	ScopeCampaignRead, ScopeCampaignWrite, ScopeSettingsRead, ScopeSettingsWrite, ScopeBillingWrite,
	ScopeCreditsRead, ScopeAuditRead, ScopePrivacyExport,
}

// AllScopes returns every known scope (a copy).
func AllScopes() []Scope { return slices.Clone(allScopes) }

// Valid reports whether s is a known scope.
func (s Scope) Valid() bool { return slices.Contains(allScopes, s) }

// ParseScopes validates and de-duplicates scopes, preserving order.
func ParseScopes(in []string) ([]Scope, error) {
	out := make([]Scope, 0, len(in))
	for _, raw := range in {
		s := Scope(raw)
		if !s.Valid() {
			return nil, Invalid("scopes", "unknown scope "+quoteShort(raw))
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// StreamScope returns the scope required to send on stream.
func StreamScope(stream Stream) Scope {
	if stream == StreamMarketing {
		return ScopeSendMkt
	}
	return ScopeSendTx
}

// Principal is the authenticated caller of a Mail Core RPC. It is derived
// from the credential, never from request bodies.
type Principal struct {
	// OrgID is the tenant every operation is scoped to.
	OrgID OrgID
	// CredentialID is the credential that authenticated the call.
	CredentialID CredentialID
	// Kind is the credential kind.
	Kind CredentialKind
	// Scopes are the granted permissions.
	Scopes []Scope
	// DomainID, when set, restricts the principal to one domain.
	DomainID DomainID
	// AllowedFrom, when set, is the only sender address allowed.
	AllowedFrom string
	// GrantID is set instead of CredentialID when an OAuth access token
	// authenticated the call: the grant (token family) it was issued under.
	GrantID OAuthGrantID
	// UserID is the user who consented to the OAuth grant (OAuth only).
	UserID UserID
	// DeviceCredentialID is set instead of CredentialID when a mailbox app
	// password authenticated the call (SMTP submission by a mail client).
	DeviceCredentialID AppPasswordID
	// MailboxID and MailboxAddress name the mailbox of an app password
	// principal, which may only send as that mailbox or as an alias of the
	// same organization that targets it.
	MailboxID      MailboxID
	MailboxAddress string
}

// ActorID identifies what authenticated the call, for the audit log, the
// per-token send budget and idempotency fingerprints: the credential ID of
// a key, the grant ID of an OAuth access token (stable across refresh
// rotation, so rotating tokens never resets a budget), or the member of a
// console session (stable across the member's sessions).
func (p Principal) ActorID() string {
	if p.Kind == CredentialSession {
		return string(p.UserID)
	}
	if p.GrantID != "" {
		return string(p.GrantID)
	}
	if p.DeviceCredentialID != "" {
		return string(p.DeviceCredentialID)
	}
	return string(p.CredentialID)
}

// HasScope reports whether the principal was granted s.
func (p Principal) HasScope(s Scope) bool { return slices.Contains(p.Scopes, s) }

// HasAllScopes reports whether the principal was granted every scope in ss.
func (p Principal) HasAllScopes(ss ...Scope) bool {
	for _, s := range ss {
		if !p.HasScope(s) {
			return false
		}
	}
	return true
}

func quoteShort(s string) string {
	const maxLen = 40
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return `"` + s + `"`
}
