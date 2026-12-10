package model

import (
	"net/url"
	"strings"
	"time"
)

// Inbox limits (docs/INBOX.md §2).
const (
	// DefaultMailboxQuota is the quota of a mailbox created without one
	// (10 GiB).
	DefaultMailboxQuota int64 = 10 << 30
	// MinMailboxQuota is the smallest quota (1 MiB).
	MinMailboxQuota int64 = 1 << 20
	// MaxMailboxQuota is the largest quota (1 TiB).
	MaxMailboxQuota int64 = 1 << 40
	// MaxLocalPartLen bounds a local part (RFC 5321 §4.5.3.1.1).
	MaxLocalPartLen = 64
	// MaxAliasTargets bounds the targets of one alias.
	MaxAliasTargets = 20
	// MaxRoutesPerDomain bounds the inbound routes of one domain, so a
	// recipient is resolved against a bounded list.
	MaxRoutesPerDomain = 100
	// MaxRouteURLLen bounds a route's webhook URL.
	MaxRouteURLLen = 2048
	// CatchAllLocalPart is the local part of a domain's catch-all alias.
	CatchAllLocalPart = "*"
	// DefaultShard is the Stalwart shard new inbound domains are assigned to.
	DefaultShard = "default"
	// MaxShardLen bounds a shard name.
	MaxShardLen = 32
	// MaxAddressLen bounds an envelope address (RFC 5321 path limit).
	MaxAddressLen = 254
)

// MailboxStatus is how far Stalwart has applied a mailbox.
type MailboxStatus string

// Mailbox states.
const (
	MailboxProvisioning MailboxStatus = "provisioning"
	MailboxActive       MailboxStatus = "active"
	MailboxFailed       MailboxStatus = "failed"
)

// Valid reports whether s is a known status.
func (s MailboxStatus) Valid() bool {
	return s == MailboxProvisioning || s == MailboxActive || s == MailboxFailed
}

// Provisioning failure codes (Mailbox.StatusReason). They are a closed set:
// Stalwart's own error text is never stored.
const (
	MailboxRejected    = "rejected"
	MailboxConflict    = "conflict"
	MailboxUnavailable = "unavailable"
)

// ValidMailboxStatusReason reports whether r is a known failure code.
func ValidMailboxStatusReason(r string) bool {
	return r == MailboxRejected || r == MailboxConflict || r == MailboxUnavailable
}

// InboundSettings is whether a domain receives mail.
type InboundSettings struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
	// Enabled reports whether the domain receives mail.
	Enabled bool
	// Shard is the Stalwart shard serving the domain.
	Shard string
	// UpdatedAt is the time of the last change.
	UpdatedAt time.Time
}

// InboundDomain is a domain with inbound mail enabled, as the reconciler
// sees it across organizations.
type InboundDomain struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
	// Name is the domain name.
	Name string
}

// Mailbox is a mailbox of a domain (docs/INBOX.md §2).
type Mailbox struct {
	// ID is the mailbox ID.
	ID MailboxID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
	// LocalPart is the canonical local part.
	LocalPart string
	// QuotaBytes is the storage quota.
	QuotaBytes int64
	// OwnerUserID is the owning console user (optional).
	OwnerUserID UserID
	// Active reports whether the mailbox receives mail and accepts logins.
	Active bool
	// RetentionDays is how many days mail is kept before concord-inbox
	// deletes it from the mail server and the search index; 0 keeps mail
	// until the user deletes it.
	RetentionDays int
	// Status is how far Stalwart has applied the mailbox.
	Status MailboxStatus
	// StatusReason is the failure code while Status is MailboxFailed.
	StatusReason string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// UpdatedAt is the time of the last tenant change; status reports do
	// not move it.
	UpdatedAt time.Time
}

// MailboxStatusReport is the reconciler's outcome for a mailbox.
type MailboxStatusReport struct {
	// Status is MailboxActive or MailboxFailed.
	Status MailboxStatus
	// Reason is the failure code of MailboxFailed.
	Reason string
	// ObservedUpdatedAt is the mailbox's UpdatedAt the reconciler applied;
	// a report about an older version changes nothing.
	ObservedUpdatedAt time.Time
}

// CheckMailboxStatusReport validates r.
func CheckMailboxStatusReport(r MailboxStatusReport) error {
	switch {
	case r.Status != MailboxActive && r.Status != MailboxFailed:
		return Invalid("status", "must be active or failed")
	case r.Status == MailboxActive && r.Reason != "":
		return Invalid("status_reason", "must be empty for an active mailbox")
	case r.Status == MailboxFailed && !ValidMailboxStatusReason(r.Reason):
		return Invalid("status_reason", "must be rejected, conflict or unavailable")
	case r.ObservedUpdatedAt.IsZero():
		return Invalid("observed_update_time", "is required")
	}
	return nil
}

// Alias delivers one address of a domain to mailboxes.
type Alias struct {
	// ID is the alias ID.
	ID AliasID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
	// LocalPart is the canonical local part, or CatchAllLocalPart.
	LocalPart string
	// Targets are canonical addresses of mailboxes of the organization.
	Targets []string
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// CatchAll reports whether the alias is the domain's catch-all.
func (a *Alias) CatchAll() bool { return a.LocalPart == CatchAllLocalPart }

// InboundRoute posts mail for matching addresses to a webhook.
type InboundRoute struct {
	// ID is the route ID.
	ID InboundRouteID
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain.
	DomainID DomainID
	// Pattern is the canonical local-part pattern (CanonicalRoutePattern).
	Pattern string
	// WebhookURL is the https URL.
	WebhookURL string
	// StripReplies asks for stripped_text.
	StripReplies bool
	// SecretSealed is the signing secret, envelope-encrypted with
	// InboundRouteSecretAAD.
	SecretSealed []byte
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// InboundRouteSecretAAD binds a sealed route signing secret to its route.
func InboundRouteSecretAAD(orgID OrgID, id InboundRouteID) []byte {
	return []byte("inbound_route.secret|" + string(orgID) + "|" + string(id))
}

// localPartByte reports whether c may appear in a canonical local part.
// The set is deliberately narrower than RFC 5322's dot-atom: no quoting, no
// characters that Stalwart, Sieve or a shell would treat specially.
func localPartByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '+' || c == '-'
}

// CanonicalLocalPart lower-cases and validates a mailbox or alias local
// part: 1-64 characters [a-z0-9._+-], not starting or ending with "." and
// without "..". Its output is accepted and maps to itself.
func CanonicalLocalPart(raw string) (string, error) {
	bad := Invalid("local_part", "must be 1-64 characters a-z, 0-9, '.', '_', '+' or '-', not starting or ending with '.' and without '..'")
	if raw == "" || len(raw) > MaxLocalPartLen {
		return "", bad
	}
	s := strings.ToLower(raw)
	for i := range len(s) {
		if !localPartByte(s[i]) {
			return "", bad
		}
	}
	if s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return "", bad
	}
	return s, nil
}

// CanonicalRoutePattern lower-cases and validates a route's local-part
// pattern: the local-part characters plus at most one "*", 1-64
// characters, no "..", and not starting or ending with ".". Its output is
// accepted and maps to itself.
func CanonicalRoutePattern(raw string) (string, error) {
	bad := Invalid("match_pattern", "must be 1-64 local-part characters with at most one '*', for example reply+*")
	if raw == "" || len(raw) > MaxLocalPartLen || strings.Count(raw, "*") > 1 {
		return "", bad
	}
	s := strings.ToLower(raw)
	for i := range len(s) {
		if s[i] != '*' && !localPartByte(s[i]) {
			return "", bad
		}
	}
	if s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return "", bad
	}
	return s, nil
}

// MatchRoutePattern reports whether the canonical local part matches the
// canonical pattern. "*" matches any run of characters, including none.
func MatchRoutePattern(pattern, local string) bool {
	prefix, suffix, wild := strings.Cut(pattern, "*")
	if !wild {
		return pattern == local
	}
	return len(local) >= len(prefix)+len(suffix) && strings.HasPrefix(local, prefix) && strings.HasSuffix(local, suffix)
}

// RouteSpecificity orders matching patterns: an exact pattern beats any
// wildcard, and a longer literal part beats a shorter one.
func RouteSpecificity(pattern string) int {
	if !strings.Contains(pattern, "*") {
		return MaxLocalPartLen + 1
	}
	return len(pattern) - 1
}

// SplitAddress splits a canonical address into its local part and domain.
// ok is false unless there is exactly one "@" with text on both sides.
func SplitAddress(addr string) (local, domain string, ok bool) {
	local, domain, found := strings.Cut(addr, "@")
	if !found || local == "" || domain == "" || strings.Contains(domain, "@") {
		return "", "", false
	}
	return local, domain, true
}

// ValidShard reports whether s is a shard name: 1-32 characters [a-z0-9-].
func ValidShard(s string) bool {
	if s == "" || len(s) > MaxShardLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// CheckInboundSettings validates s for orgID.
func CheckInboundSettings(orgID OrgID, s *InboundSettings) error {
	switch {
	case orgID == "" || s.OrgID != orgID || s.DomainID == "":
		return Invalid("inbound_settings", "domain_id is required and org_id must match the tenant")
	case !ValidShard(s.Shard):
		return Invalid("shard", "must be 1-32 characters [a-z0-9-]")
	case s.UpdatedAt.IsZero():
		return Invalid("updated_at", "must be set")
	}
	return nil
}

// CheckMailbox validates m for orgID.
func CheckMailbox(orgID OrgID, mailbox *Mailbox) error {
	if orgID == "" || mailbox.OrgID != orgID || mailbox.ID == "" || mailbox.DomainID == "" {
		return Invalid("mailbox", "id and domain_id are required and org_id must match the tenant")
	}
	if lp, err := CanonicalLocalPart(mailbox.LocalPart); err != nil || lp != mailbox.LocalPart {
		return Invalid("local_part", "must be a canonical local part")
	}
	switch {
	case mailbox.QuotaBytes < MinMailboxQuota || mailbox.QuotaBytes > MaxMailboxQuota:
		return Invalid("quota_bytes", "must be between 1 MiB and 1 TiB")
	case mailbox.CreatedAt.IsZero() || mailbox.UpdatedAt.IsZero():
		return Invalid("created_at", "created_at and updated_at must be set")
	}
	if err := CheckRetentionDays(mailbox.RetentionDays); err != nil {
		return err
	}
	if err := checkMailboxStatus(mailbox.Status, mailbox.StatusReason); err != nil {
		return err
	}
	if mailbox.OwnerUserID != "" {
		if _, err := ParseUserID(string(mailbox.OwnerUserID)); err != nil {
			return err
		}
	}
	return nil
}

// checkMailboxStatus validates a stored status and its reason.
func checkMailboxStatus(status MailboxStatus, reason string) error {
	switch {
	case !status.Valid():
		return Invalid("status", "must be provisioning, active or failed")
	case (status == MailboxFailed) != (reason != ""):
		return Invalid("status_reason", "is set exactly when the status is failed")
	case reason != "" && !ValidMailboxStatusReason(reason):
		return Invalid("status_reason", "must be rejected, conflict or unavailable")
	}
	return nil
}

// checkAliasTargets validates an alias's targets: 1-20 distinct canonical
// addresses.
func checkAliasTargets(targets []string) error {
	if len(targets) == 0 || len(targets) > MaxAliasTargets {
		return Invalid("targets", "must list 1-20 addresses")
	}
	seen := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		n, err := NormalizeEmail(t)
		if err != nil || n != t || len(t) > MaxAddressLen {
			return Invalid("targets", "must be canonical addresses")
		}
		if _, dup := seen[t]; dup {
			return Invalid("targets", "must not repeat an address")
		}
		seen[t] = struct{}{}
	}
	return nil
}

// CheckAlias validates a for orgID.
func CheckAlias(orgID OrgID, alias *Alias) error {
	if orgID == "" || alias.OrgID != orgID || alias.ID == "" || alias.DomainID == "" {
		return Invalid("alias", "id and domain_id are required and org_id must match the tenant")
	}
	if alias.LocalPart != CatchAllLocalPart {
		if lp, err := CanonicalLocalPart(alias.LocalPart); err != nil || lp != alias.LocalPart {
			return Invalid("local_part", "must be a canonical local part or *")
		}
	}
	if err := checkAliasTargets(alias.Targets); err != nil {
		return err
	}
	if alias.CreatedAt.IsZero() {
		return Invalid("created_at", "must be set")
	}
	return nil
}

// CheckInboundRoute validates r for orgID.
func CheckInboundRoute(orgID OrgID, route *InboundRoute) error {
	if orgID == "" || route.OrgID != orgID || route.ID == "" || route.DomainID == "" {
		return Invalid("inbound_route", "id and domain_id are required and org_id must match the tenant")
	}
	if p, err := CanonicalRoutePattern(route.Pattern); err != nil || p != route.Pattern {
		return Invalid("match_pattern", "must be a canonical pattern")
	}
	u, err := url.Parse(route.WebhookURL)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || len(route.WebhookURL) > MaxRouteURLLen:
		return Invalid("webhook_url", "must be an https URL of at most 2048 bytes")
	case len(route.SecretSealed) == 0:
		return Invalid("signing_secret", "the sealed secret is required")
	case route.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return nil
}
