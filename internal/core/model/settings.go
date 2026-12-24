package model

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits of the settings catalog's stored rows (ADR-032).
const (
	// MaxSettingKeyLen bounds a dotted setting key.
	MaxSettingKeyLen = 64
	// MaxSettingValueLen bounds the canonical text of a stored value.
	MaxSettingValueLen = 2048
	// MaxSettingReasonLen bounds the reason of a staff override.
	MaxSettingReasonLen = 500
	// MaxSettingTicketLen bounds the ticket reference of a staff override.
	MaxSettingTicketLen = 64
	// MaxSettingActorLen bounds a staff identifier.
	MaxSettingActorLen = 64
	// MaxSettingRows bounds the rows one organization (or the platform) can
	// hold: the catalog is small, and every list query is bounded by it.
	MaxSettingRows = 500
	// MaxSettingOverrideHorizon is how far ahead an override may expire.
	MaxSettingOverrideHorizon = 366 * 24 * time.Hour
)

var (
	settingKeyRE    = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	settingTicketRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./#-]*$`)
	settingActorRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]*$`)
)

// ValidSettingKey reports whether key has the shape of a catalog key: two
// or more lower-case dotted segments, such as "sending.daily_quota".
func ValidSettingKey(key string) bool {
	return len(key) <= MaxSettingKeyLen && settingKeyRE.MatchString(key)
}

// ValidSettingActor reports whether who is a well-formed staff identifier
// or console actor reference.
func ValidSettingActor(who string) bool {
	return len(who) <= MaxSettingActorLen && settingActorRE.MatchString(who)
}

func validSettingValue(value string) error {
	if value == "" || len(value) > MaxSettingValueLen || !utf8.ValidString(value) {
		return Invalid("value", "must be 1 to 256 characters")
	}
	return nil
}

// OrgSetting is an organization's own value of one catalog setting. Value is
// the canonical text of the setting's type (the settings catalog encodes and
// decodes it).
type OrgSetting struct {
	// Key is the catalog key.
	Key string
	// Value is the canonical text of the value.
	Value string
	// UpdatedBy names the actor of the last change (an opaque credential,
	// grant or user reference).
	UpdatedBy string
	// UpdatedAt is the time of the last change.
	UpdatedAt time.Time
}

// Validate checks the fields the store relies on.
func (s OrgSetting) Validate() error {
	switch {
	case !ValidSettingKey(s.Key):
		return Invalid("key", "is not a setting key")
	case !ValidSettingActor(s.UpdatedBy):
		return Invalid("updated_by", "must be 1 to 64 identifier characters")
	case s.UpdatedAt.IsZero():
		return Invalid("updated_at", "is required")
	}
	return validSettingValue(s.Value)
}

// SettingOverride is a staff override of one setting of one organization
// (ADR-032 point 2): it may exceed the plan, needs a reason and a ticket,
// and stops applying at ExpiresAt.
type SettingOverride struct {
	// Key is the catalog key.
	Key string
	// Value is the canonical text of the overriding value.
	Value string
	// Reason says why staff made the exception.
	Reason string
	// Ticket references the support ticket.
	Ticket string
	// ExpiresAt ends the override; the zero time means it does not expire.
	ExpiresAt time.Time
	// CreatedBy is the staff member who made it.
	CreatedBy string
	// CreatedAt is when it was made.
	CreatedAt time.Time
}

// Active reports whether the override applies at now: it has not expired.
func (o SettingOverride) Active(now time.Time) bool {
	return o.ExpiresAt.IsZero() || now.Before(o.ExpiresAt)
}

// Validate checks the fields the store relies on.
func (o SettingOverride) Validate() error {
	switch {
	case !ValidSettingKey(o.Key):
		return Invalid("key", "is not a setting key")
	case strings.TrimSpace(o.Reason) == "" || utf8.RuneCountInString(o.Reason) > MaxSettingReasonLen:
		return Invalid("reason", "must be 1 to 500 characters")
	case len(o.Ticket) > MaxSettingTicketLen || !settingTicketRE.MatchString(o.Ticket):
		return Invalid("ticket", "must be a ticket reference of 1 to 64 characters")
	case !ValidSettingActor(o.CreatedBy):
		return Invalid("created_by", "must be 1 to 64 identifier characters")
	case o.CreatedAt.IsZero():
		return Invalid("created_at", "is required")
	}
	return validSettingValue(o.Value)
}

// PlatformSetting is the platform-wide value staff set for one setting; it
// replaces the catalog default for every organization (ADR-032 point 2.1).
type PlatformSetting struct {
	// Key is the catalog key.
	Key string
	// Value is the canonical text of the value.
	Value string
	// UpdatedBy is the staff member who set it.
	UpdatedBy string
	// UpdatedAt is when it was set.
	UpdatedAt time.Time
}

// Validate checks the fields the store relies on.
func (s PlatformSetting) Validate() error {
	return OrgSetting(s).Validate()
}
