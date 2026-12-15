package model

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits of contacts and audiences (docs/API.md "Contacts and audiences").
const (
	// MaxContactAttributesBytes bounds the compact JSON of a contact's
	// attributes (the Liquid variables of its messages).
	MaxContactAttributesBytes = 16 * 1024
	// MaxContactAttributes bounds the number of top-level attributes.
	MaxContactAttributes = 100
	// MaxAttributeDepth bounds the nesting of an attribute value.
	MaxAttributeDepth = 3
	// MaxConsentSourceLen bounds consent_source.
	MaxConsentSourceLen = 64
	// MaxAudienceNameLen bounds an audience name in characters.
	MaxAudienceNameLen = 120
	// MaxContactBatch bounds one UpsertContacts call and one add or remove
	// of audience members.
	MaxContactBatch = 1000
	// MaxAudienceMembersPerCall is MaxContactBatch under the name the
	// audience calls use.
	MaxAudienceMembersPerCall = MaxContactBatch
)

// ContactStatus is the marketing state of a contact's address. It never
// overrides the suppression list, which every send checks as well.
type ContactStatus string

// Contact statuses (PLAN.md §3 contacts.status).
const (
	// ContactPending: consent is recorded but not confirmed (double opt-in
	// outstanding). A pending contact receives no marketing mail.
	ContactPending ContactStatus = "pending"
	// ContactSubscribed may receive marketing mail.
	ContactSubscribed ContactStatus = "subscribed"
	// ContactUnsubscribed asked not to receive marketing mail.
	ContactUnsubscribed ContactStatus = "unsubscribed"
	// ContactBounced is an address that hard-bounced.
	ContactBounced ContactStatus = "bounced"
	// ContactComplained marked a message as spam. It is terminal.
	ContactComplained ContactStatus = "complained"
)

// Valid reports whether s is a known status.
func (s ContactStatus) Valid() bool {
	switch s {
	case ContactPending, ContactSubscribed, ContactUnsubscribed, ContactBounced, ContactComplained:
		return true
	default:
		return false
	}
}

// contactTransitions lists, per status, the statuses a contact may move to.
// Moving to the same status is always allowed (a no-op). A complaint is
// terminal: the person told their mailbox provider the mail is unwanted, so
// no API call may subscribe the address again.
var contactTransitions = map[ContactStatus][]ContactStatus{
	ContactPending:      {ContactSubscribed, ContactUnsubscribed, ContactBounced, ContactComplained},
	ContactSubscribed:   {ContactUnsubscribed, ContactBounced, ContactComplained},
	ContactUnsubscribed: {ContactPending, ContactSubscribed, ContactComplained},
	ContactBounced:      {ContactPending, ContactSubscribed, ContactComplained},
	ContactComplained:   nil,
}

// CanTransition reports whether a contact may move from s to next.
func (s ContactStatus) CanTransition(next ContactStatus) bool {
	if !s.Valid() || !next.Valid() {
		return false
	}
	if s == next {
		return true
	}
	for _, allowed := range contactTransitions[s] {
		if allowed == next {
			return true
		}
	}
	return false
}

// ContactStatusBefore lists the statuses from which a contact may move to
// next (next itself included): the fence of a conditional update.
func ContactStatusBefore(next ContactStatus) []ContactStatus {
	var from []ContactStatus
	for _, s := range []ContactStatus{ContactPending, ContactSubscribed, ContactUnsubscribed, ContactBounced, ContactComplained} {
		if s.CanTransition(next) {
			from = append(from, s)
		}
	}
	return from
}

// ContactStatusForSuppression is the status a contact takes when its address
// is suppressed for reason: false when the reason says nothing about the
// contact's marketing state (a virus sender is a sender-side verdict).
func ContactStatusForSuppression(reason SuppressionReason) (ContactStatus, bool) {
	switch reason {
	case SuppressHardBounce:
		return ContactBounced, true
	case SuppressComplaint:
		return ContactComplained, true
	case SuppressUnsubscribed, SuppressManual:
		return ContactUnsubscribed, true
	default:
		return "", false
	}
}

// Consent is the provenance of a contact's consent: where it came from,
// when it was given and, for a web form, from which address.
type Consent struct {
	// Source says where consent was collected: "signup_form", "import",
	// "api" and so on (lower-case letters, digits, '_', '.' and '-').
	Source string
	// At is when the person consented.
	At time.Time
	// IP is the address the consent came from; empty when unknown.
	IP string
}

var consentSourceRE = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// Validate checks the provenance against now: a source and a time are
// required, the time may not lie in the future, and the IP must be a valid
// address.
func (c Consent) Validate(now time.Time) error {
	if c.Source == "" {
		return Invalid("consent_source", "is required")
	}
	if !consentSourceRE.MatchString(c.Source) {
		return Invalid("consent_source", "must be 1-64 characters, lower-case letters, digits, '_', '.' or '-', starting with a letter")
	}
	if c.At.IsZero() {
		return Invalid("consent_at", "is required")
	}
	if c.At.After(now.Add(5 * time.Minute)) {
		return Invalid("consent_at", "must not be in the future")
	}
	if c.IP != "" {
		if _, err := netip.ParseAddr(c.IP); err != nil {
			return Invalid("consent_ip", "must be an IPv4 or IPv6 address")
		}
	}
	return nil
}

// NormalizeConsentIP returns the canonical text of ip ("" for none).
func NormalizeConsentIP(ip string) (string, error) {
	if ip == "" {
		return "", nil
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", Invalid("consent_ip", "must be an IPv4 or IPv6 address")
	}
	return addr.Unmap().String(), nil
}

// Contact is one marketing contact of an organization.
type Contact struct {
	// ID is the contact ID.
	ID ContactID
	// OrgID is the owning organization.
	OrgID OrgID
	// Email is the normalized address; unique per organization,
	// case-insensitively.
	Email string
	// Attributes are the contact's Liquid variables (a JSON object).
	Attributes map[string]any
	// Timezone is an IANA time zone name ("Europe/Berlin"); empty when
	// unknown.
	Timezone string
	// Status is the marketing state.
	Status ContactStatus
	// Consent is the provenance of the contact's consent.
	Consent Consent
	// DoubleOptInAt is when the address confirmed; zero while unconfirmed.
	DoubleOptInAt time.Time
	// CreatedAt and UpdatedAt are the row's times.
	CreatedAt, UpdatedAt time.Time
}

// ContactUpsert describes one contact to create or update by address.
type ContactUpsert struct {
	// ID is the ID a new contact gets; an existing contact keeps its own.
	ID ContactID
	// Email is the normalized address.
	Email string
	// Attributes, Timezone and Consent replace the stored values of an
	// existing contact; Status applies to a new contact only (changing the
	// status of an existing one is SetContactStatus).
	Attributes map[string]any
	Timezone   string
	Status     ContactStatus
	Consent    Consent
	// DoubleOptInAt is stored on a new contact whose Status is subscribed
	// through a confirmed address; zero otherwise.
	DoubleOptInAt time.Time
	// At is the time of the write.
	At time.Time
}

// ContactUpsertResult is the stored contact of one upsert.
type ContactUpsertResult struct {
	// Contact is the contact as stored after the upsert.
	Contact Contact
	// Created is true when the upsert created the contact.
	Created bool
}

// ContactStatusChange moves a contact to another status.
type ContactStatusChange struct {
	// To is the new status; the move must be allowed by
	// ContactStatus.CanTransition.
	To ContactStatus
	// At is the time of the change.
	At time.Time
	// ConfirmedAt, when set, is stored as double_opt_in_at (a confirmed
	// address).
	ConfirmedAt time.Time
	// Consent, when its source is set, replaces the stored provenance (a
	// re-subscription records fresh consent).
	Consent Consent
}

// ContactFilter narrows a contact list or count. The conditions combine
// with AND.
type ContactFilter struct {
	// Status keeps one status; empty keeps all.
	Status ContactStatus
	// AudienceID keeps the members of a static audience.
	AudienceID AudienceID
	// Segment keeps the contacts that match a segment filter.
	Segment *SegmentFilter
}

// ValidateContactAttributes checks the attributes of a contact: at most
// MaxContactAttributes keys of Liquid-identifier form, values that are JSON
// (string, number, boolean, null, arrays and objects of those) nested at most
// MaxAttributeDepth deep, and at most MaxContactAttributesBytes of compact
// JSON.
func ValidateContactAttributes(attributes map[string]any) error {
	if len(attributes) > MaxContactAttributes {
		return Invalid("attributes", fmt.Sprintf("at most %d attributes", MaxContactAttributes))
	}
	for key, value := range attributes {
		if !attributeKeyRE.MatchString(key) {
			return Invalid("attributes", "attribute names are 1-64 characters: letters, digits and '_', starting with a letter or '_'")
		}
		if err := checkAttributeValue(value, 1); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(attributes)
	if err != nil {
		return Invalid("attributes", "must be JSON")
	}
	if len(raw) > MaxContactAttributesBytes {
		return Invalid("attributes", fmt.Sprintf("at most %d bytes of JSON", MaxContactAttributesBytes))
	}
	return nil
}

var attributeKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

func checkAttributeValue(value any, depth int) error {
	if depth > MaxAttributeDepth {
		return Invalid("attributes", fmt.Sprintf("values nest at most %d levels", MaxAttributeDepth))
	}
	switch typed := value.(type) {
	case nil, bool, string, float64, int, int64, json.Number:
		if text, ok := typed.(string); ok && !utf8.ValidString(text) {
			return Invalid("attributes", "text must be valid UTF-8")
		}
		return nil
	case []any:
		for _, item := range typed {
			if err := checkAttributeValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		for key, item := range typed {
			if key == "" || len(key) > 64 {
				return Invalid("attributes", "nested names are 1-64 characters")
			}
			if err := checkAttributeValue(item, depth+1); err != nil {
				return err
			}
		}
		return nil
	default:
		return Invalid("attributes", "values must be JSON")
	}
}

// ValidateTimezone checks that name is an IANA time zone known to the
// runtime ("Europe/Berlin"). The empty name is valid (unknown). Names are
// loaded from the time zone database; "Local" and numeric offsets are not
// IANA names.
func ValidateTimezone(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > 64 || strings.EqualFold(name, "local") || !strings.Contains(name, "/") && name != "UTC" {
		return Invalid("timezone", "must be an IANA time zone name such as Europe/Berlin")
	}
	if _, err := time.LoadLocation(name); err != nil {
		return Invalid("timezone", "must be an IANA time zone name such as Europe/Berlin")
	}
	return nil
}

// CloneAttributes returns a deep copy of attributes (nil stays an empty
// map).
func CloneAttributes(attributes map[string]any) map[string]any {
	out := make(map[string]any, len(attributes))
	for key, value := range attributes {
		out[key] = cloneAttributeValue(value)
	}
	return out
}

func cloneAttributeValue(value any) any {
	switch typed := value.(type) {
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneAttributeValue(item)
		}
		return out
	case map[string]any:
		return CloneAttributes(typed)
	default:
		return value
	}
}

// AudienceKind says how an audience gets its members.
type AudienceKind string

// Audience kinds (PLAN.md §3 audiences.kind).
const (
	// AudienceStatic has explicit members.
	AudienceStatic AudienceKind = "static"
	// AudienceSegment is every contact that matches its filter.
	AudienceSegment AudienceKind = "segment"
)

// Valid reports whether k is a known kind.
func (k AudienceKind) Valid() bool { return k == AudienceStatic || k == AudienceSegment }

// Audience is a named set of contacts.
type Audience struct {
	// ID is the audience ID.
	ID AudienceID
	// OrgID is the owning organization.
	OrgID OrgID
	// Name is unique per organization.
	Name string
	// Kind is static or segment.
	Kind AudienceKind
	// Filter is the validated segment filter; nil for a static audience.
	Filter *SegmentFilter
	// CreatedAt and UpdatedAt are the row's times.
	CreatedAt, UpdatedAt time.Time
}

// ValidateAudienceName checks an audience name: 1 to MaxAudienceNameLen
// characters of valid text without control characters.
func ValidateAudienceName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name || utf8.RuneCountInString(name) > MaxAudienceNameLen ||
		!utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return Invalid("name", fmt.Sprintf("must be 1-%d characters without control characters or surrounding spaces", MaxAudienceNameLen))
	}
	return nil
}

// Validate checks the audience's own consistency: a name, a known kind and
// a filter exactly for segments.
func (a Audience) Validate() error {
	if err := ValidateAudienceName(a.Name); err != nil {
		return err
	}
	switch a.Kind {
	case AudienceStatic:
		if a.Filter != nil {
			return Invalid("filter", "a static audience has no filter")
		}
	case AudienceSegment:
		if a.Filter == nil {
			return Invalid("filter", "a segment audience needs a filter")
		}
		return a.Filter.Validate()
	default:
		return Invalid("kind", "must be static or segment")
	}
	return nil
}

// ImportStatus is the state of a contact import job.
type ImportStatus string

// Import job statuses.
const (
	// ImportQueued waits for the import runner.
	ImportQueued ImportStatus = "queued"
	// ImportRunning is being processed (or was, and its lease ran out).
	ImportRunning ImportStatus = "running"
	// ImportSucceeded finished; per-row problems are in the counts.
	ImportSucceeded ImportStatus = "succeeded"
	// ImportFailed stopped without importing (the file was refused).
	ImportFailed ImportStatus = "failed"
)

// Valid reports whether s is a known status.
func (s ImportStatus) Valid() bool {
	switch s {
	case ImportQueued, ImportRunning, ImportSucceeded, ImportFailed:
		return true
	default:
		return false
	}
}

// Done reports whether the job has finished.
func (s ImportStatus) Done() bool { return s == ImportSucceeded || s == ImportFailed }

// Provenance says how much the customer vouches for the consent of the
// contacts in an import.
type Provenance string

const (
	// ProvenanceKnown: the customer attests that every row carries real
	// consent evidence; contacts become subscribed.
	ProvenanceKnown Provenance = "known"
	// ProvenanceUnknown: the origin of the list is not vouched for; every
	// contact stays pending until it confirms by double opt-in.
	ProvenanceUnknown Provenance = "unknown"
)

// Valid reports whether p is a known provenance.
func (p Provenance) Valid() bool { return p == ProvenanceKnown || p == ProvenanceUnknown }

// Import failure codes (ImportJob.FailureCode) and row error codes
// (ImportRowError.Code). They are fixed classifications: a job never stores
// the text of a cell.
const (
	ImportFailureMissingColumns = "missing_columns"
	ImportFailureTooManyRows    = "too_many_rows"
	ImportFailureTooLarge       = "file_too_large"
	ImportFailureUnreadable     = "file_unreadable"
	ImportFailureAbandoned      = "abandoned"
	ImportFailureNoData         = "no_data"

	ImportRowInvalidEmail    = "invalid_email"
	ImportRowInvalidConsent  = "invalid_consent"
	ImportRowInvalidTimezone = "invalid_timezone"
	ImportRowInvalidAttrs    = "invalid_attributes"
	ImportRowMalformed       = "malformed_row"
	ImportRowDuplicate       = "duplicate_email"
)

// MaxImportRowErrors bounds the row errors a job keeps.
const MaxImportRowErrors = 20

// ImportRowError is one rejected row of an import: where it was and why,
// never what it contained.
type ImportRowError struct {
	// Row is the 1-based line of the file (the header is row 1).
	Row int `json:"row"`
	// Field is the column the problem is in; empty when it is the row.
	Field string `json:"field,omitempty"`
	// Code is one of the ImportRow* codes.
	Code string `json:"code"`
}

// ImportJob is an asynchronous CSV import.
type ImportJob struct {
	// ID is the job ID.
	ID ImportJobID
	// OrgID is the owning organization.
	OrgID OrgID
	// Status is the job state.
	Status ImportStatus
	// Provenance is what the customer vouched for.
	Provenance Provenance
	// BlobKey names the uploaded file in the blob store until the job is
	// done.
	BlobKey string
	// SizeBytes is the size of the upload.
	SizeBytes int64
	// Attempts counts the claims; a lost claim is retried.
	Attempts int
	// LeaseUntil is when the current claim ends (a queued job is due at its
	// creation).
	LeaseUntil time.Time
	// TotalRows counts the data rows read.
	TotalRows int
	// Created, Updated, Duplicates, Invalid and Suppressed partition the
	// rows: new contacts, existing contacts changed, repeated addresses in
	// the file, rejected rows, and rows whose address is on the suppression
	// list (counted in Created or Updated too, as unsubscribed, bounced or
	// complained).
	Created, Updated, Duplicates, Invalid, Suppressed int
	// Errors are the first rejected rows (at most MaxImportRowErrors).
	Errors []ImportRowError
	// FailureCode is set on a failed job.
	FailureCode string
	// CreatedAt, StartedAt and FinishedAt are the job's times (zero when
	// not reached).
	CreatedAt, StartedAt, FinishedAt time.Time
}
