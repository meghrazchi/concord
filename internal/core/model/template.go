package model

import (
	"regexp"
	"time"
)

// Template ID prefixes (docs/API.md §2).
const (
	// PrefixTemplate starts every TemplateID ("tpl_...").
	PrefixTemplate = "tpl"
	// PrefixTemplateVersion starts every TemplateVersionID ("tpv_...").
	PrefixTemplateVersion = "tpv"
)

// TemplateID identifies a template ("tpl_...").
type TemplateID string

// NewTemplateID formats u as a TemplateID.
func NewTemplateID(u UUID) TemplateID { return TemplateID(formatID(PrefixTemplate, u)) }

// ParseTemplateID validates s and returns it as a TemplateID.
func ParseTemplateID(s string) (TemplateID, error) {
	return parseTyped[TemplateID](PrefixTemplate, "template_id", s)
}

// UUID returns the underlying UUID.
func (id TemplateID) UUID() (UUID, error) { return parseID(PrefixTemplate, "template_id", string(id)) }

// TemplateVersionID identifies one version of a template ("tpv_...").
type TemplateVersionID string

// NewTemplateVersionID formats u as a TemplateVersionID.
func NewTemplateVersionID(u UUID) TemplateVersionID {
	return TemplateVersionID(formatID(PrefixTemplateVersion, u))
}

// ParseTemplateVersionID validates s and returns it as a TemplateVersionID.
func ParseTemplateVersionID(s string) (TemplateVersionID, error) {
	return parseTyped[TemplateVersionID](PrefixTemplateVersion, "version_id", s)
}

// UUID returns the underlying UUID.
func (id TemplateVersionID) UUID() (UUID, error) {
	return parseID(PrefixTemplateVersion, "version_id", string(id))
}

// Limits of the template store (PLAN.md §3 block 7).
const (
	// MaxTemplateSlugLength is the longest template slug.
	MaxTemplateSlugLength = 64
	// MaxTemplateNameLength is the longest template name, in bytes.
	MaxTemplateNameLength = 200
)

var templateSlugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9_-]{0,62}[a-z0-9])?$`)

// ValidateTemplateSlug checks a template slug: 1-64 characters of
// [a-z0-9_-] starting and ending with a letter or digit. Slugs are the
// stable handle of the send API (template_slug), so they are lower-case
// and URL-safe.
func ValidateTemplateSlug(slug string) error {
	if !templateSlugPattern.MatchString(slug) {
		return Invalid("slug", "must be 1-64 characters of a-z, 0-9, '-' and '_', starting and ending with a letter or digit")
	}
	return nil
}

// Template is a named, versioned message template of one stream
// (PLAN.md §3 templates). Its content lives in TemplateVersions; the active
// version is the one a send by slug uses.
type Template struct {
	// ID is the template ID.
	ID TemplateID
	// OrgID is the owning organization.
	OrgID OrgID
	// Slug is the unique, stable handle ("receipt").
	Slug string
	// Name is the display name.
	Name string
	// Stream is the stream the template may be sent on.
	Stream Stream
	// ActiveVersionID is the published version; empty until the first
	// publish.
	ActiveVersionID TemplateVersionID
	// ActiveVersion is the number of the published version (0 when none).
	ActiveVersion int
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// TemplateVersion is one immutable revision of a template.
type TemplateVersion struct {
	// ID is the version ID.
	ID TemplateVersionID
	// OrgID is the owning organization.
	OrgID OrgID
	// TemplateID is the template the version belongs to.
	TemplateID TemplateID
	// Number is the 1-based version number, assigned by the store.
	Number int
	// Subject is the Liquid source of the subject line.
	Subject string
	// MJMLSource is the MJML source, empty for a template written as HTML.
	MJMLSource string
	// HTML is the HTML with its Liquid markup left in (compiled from
	// MJMLSource, or the HTML source as written).
	HTML string
	// PlainText is the Liquid source of the plain-text part.
	PlainText string
	// RequiredVars are the variables a send must supply, sorted.
	RequiredVars []string
	// CreatedAt is the creation time.
	CreatedAt time.Time
}

// CheckTemplate applies the ports.TemplateStore create rules to t for orgID.
func CheckTemplate(orgID OrgID, template *Template) error {
	switch {
	case template.ID == "" || orgID == "" || template.OrgID != orgID:
		return Invalid("template", "id is required and org_id must match the tenant")
	case !template.Stream.Valid():
		return Invalid("stream", "must be transactional or marketing")
	case template.Name == "" || len(template.Name) > MaxTemplateNameLength:
		return Invalid("name", "must be 1-200 bytes")
	case template.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return ValidateTemplateSlug(template.Slug)
}

// CheckTemplateVersion applies the ports.TemplateStore version rules to v
// for orgID.
func CheckTemplateVersion(orgID OrgID, v *TemplateVersion) error {
	switch {
	case v.ID == "" || v.TemplateID == "" || orgID == "" || v.OrgID != orgID:
		return Invalid("template_version", "id and template_id are required and org_id must match the tenant")
	case v.HTML == "":
		return Invalid("html", "the compiled HTML is required")
	case v.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return nil
}
