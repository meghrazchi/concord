package ports

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Limits of the template store.
const (
	// MaxTemplates bounds the templates of one organization
	// (CreateTemplate enforces it).
	MaxTemplates = 500
	// MaxTemplateVersions bounds the versions of one template
	// (AddTemplateVersion enforces it).
	MaxTemplateVersions = 1000
)

// MJMLCompiler turns MJML into responsive HTML (ADR-007). The Liquid markup
// of the source passes through untouched. Drivers: the wazero-hosted MJML
// engine (internal/core/template/mjmlwasm) and test fakes.
type MJMLCompiler interface {
	// Compile returns the HTML of an MJML document. Errors: ErrInvalid
	// (model.Invalid) when the markup is wrong, with a message that names
	// the offending line; ErrUnavailable when the engine fails or times
	// out.
	Compile(ctx context.Context, mjml string) (string, error)
}

// TemplateStore persists templates and their immutable versions
// (PLAN.md §3 templates, template_versions).
type TemplateStore interface {
	// CreateTemplate stores t in orgID. Errors: ErrNotFound when orgID
	// does not exist; ErrConflict when the slug or ID is taken; ErrInvalid
	// (model.CheckTemplate) for malformed input or when orgID already has
	// MaxTemplates templates.
	CreateTemplate(ctx context.Context, orgID model.OrgID, t model.Template) error
	// GetTemplate returns one template of orgID with its active version
	// number. Errors: ErrNotFound.
	GetTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) (model.Template, error)
	// GetTemplateBySlug is GetTemplate by slug (case-insensitive).
	GetTemplateBySlug(ctx context.Context, orgID model.OrgID, slug string) (model.Template, error)
	// ListTemplates returns orgID's templates, newest first.
	ListTemplates(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Template], error)
	// RenameTemplate changes the display name. Errors: ErrNotFound.
	RenameTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID, name string) (model.Template, error)
	// DeleteTemplate deletes the template and every version. Errors:
	// ErrNotFound.
	DeleteTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) error
	// AddTemplateVersion stores v as the next version of its template and
	// returns it with its number (the highest number plus one, assigned
	// atomically). Errors: ErrNotFound when the template does not exist in
	// orgID; ErrInvalid (model.CheckTemplateVersion) for malformed input
	// or when the template has MaxTemplateVersions versions.
	AddTemplateVersion(ctx context.Context, orgID model.OrgID, v model.TemplateVersion) (model.TemplateVersion, error)
	// GetTemplateVersion returns version number of a template. Errors:
	// ErrNotFound.
	GetTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.TemplateVersion, error)
	// GetTemplateVersionByID returns one version. Errors: ErrNotFound.
	GetTemplateVersionByID(ctx context.Context, orgID model.OrgID, id model.TemplateVersionID) (model.TemplateVersion, error)
	// ListTemplateVersions returns a template's versions, newest first.
	// Errors: ErrNotFound when the template does not exist in orgID.
	ListTemplateVersions(ctx context.Context, orgID model.OrgID, id model.TemplateID, page model.PageRequest) (model.Page[model.TemplateVersion], error)
	// ActivateTemplateVersion makes the version number the template's
	// active one and returns the template. Errors: ErrNotFound.
	ActivateTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.Template, error)
}
