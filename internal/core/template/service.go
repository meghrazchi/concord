// Package template is the template use case of the Mail Core
// (TemplateService): versioned MJML and Liquid templates with previews, a
// spam-score lint, and the rendering a send by template_slug uses
// (docs/API.md §7, ADR-007).
//
// A template has a stable slug, a stream and a list of immutable versions;
// the published (active) version is the one a send renders. A version keeps
// the author's MJML, the HTML compiled from it with the Liquid markup left
// in, the Liquid subject and plain-text part, and the variables the
// template needs, derived from the source.
//
// Security properties:
//
//   - Template source is written by a tenant, and the variables of a send
//     come from that tenant's customers. Liquid runs in a sandbox
//     (Sandbox): no file system, no includes, a timeout, an output cap, a
//     loop and range cap, size-checked variables, and HTML escaping of
//     every {{ variable }} in the HTML part.
//   - MJML runs as WebAssembly (ports.MJMLCompiler) with size, depth and
//     time limits.
//   - Rendered HTML is refused when it links to a javascript:, vbscript: or
//     data: URL or carries a script element.
//   - Rendered content and variables are never logged.
//   - A send by template renders here and then takes the normal send path,
//     so every policy gate (content lint included) applies to the result.
package template

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operations and audit actions.
const (
	OperationUpsert = "template.upsert"
	ActionUpsert    = "template.upsert"
	ActionPublish   = "template.publish"
	ActionDelete    = "template.delete"
)

// ContentLinter scores a message's content for an organization without
// sending it (policy.Engine).
type ContentLinter interface {
	// LintContent returns the content verdict of raw for org.
	LintContent(ctx context.Context, org model.OrgID, raw []byte) (policy.ContentReport, error)
}

// Deps are the dependencies of Service; all but Lint and Logger are
// required.
type Deps struct {
	// Templates stores templates and versions.
	Templates ports.TemplateStore
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves the idempotency keys of Upsert.
	Idempotency ports.IdempotencyStore
	// IDs generates template, version and draft message IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records upserts, publishes and deletes.
	Audit *audit.Recorder
	// Compiler compiles sources and renders versions.
	Compiler *Compiler
	// Lint, when set, scores rendered content (wire the policy engine).
	// Without it the lint of a preview is absent.
	Lint ContentLinter
	// Logger receives operational logs (never content or variables).
	Logger *slog.Logger
}

// Service implements the TemplateService use cases. It is safe for
// concurrent use.
type Service struct {
	d    Deps
	once audit.Idempotent
}

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Templates == nil || deps.Tx == nil || deps.Idempotency == nil || deps.IDs == nil || deps.Clock == nil ||
		deps.Audit == nil || deps.Compiler == nil {
		return nil, errors.New("template: every dependency except Lint and Logger is required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}}, nil
}

func requireScope(principal model.Principal, scope model.Scope) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

// translate maps the sandbox's failure classes to the reasons of the API.
func translate(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrVariables):
		return model.Invalid("variables", Message(err))
	case errors.Is(err, ErrSyntax), errors.Is(err, ErrLimit), errors.Is(err, ErrRender), errors.Is(err, ErrUnsafeContent):
		return model.Reject(reason.TemplateInvalid, Message(err)) //nolint:wrapcheck // a rejection is returned as is
	default:
		return err
	}
}

// notFound turns a store miss into TEMPLATE_NOT_FOUND.
func notFound(err error, what string) error {
	if errors.Is(err, model.ErrNotFound) {
		return model.Reject(reason.TemplateNotFound, what+" was not found") //nolint:wrapcheck // a rejection is returned as is
	}
	return err
}

// UpsertInput describes a new version of a template, creating the template
// when its slug is new.
type UpsertInput struct {
	// Slug is the template's stable handle.
	Slug string
	// Name is the display name.
	Name string
	// Stream is the stream of a new template; an existing template keeps
	// its own and a different value is refused. StreamAll means
	// transactional.
	Stream model.Stream
	// Source is the new version's text.
	Source Source
	// Publish makes the new version the active one.
	Publish bool
	// IdempotencyKey makes retries return the same version.
	IdempotencyKey string
}

// Saved is the outcome of Upsert.
type Saved struct {
	// Template is the template after the change.
	Template model.Template
	// Version is the version that was stored.
	Version model.TemplateVersion
	// Lint is the content lint of the version rendered with placeholder
	// variables; nil when the lint is not configured or failed. Findings
	// are warnings: they never fail the upsert.
	Lint *policy.ContentReport
}

// Upsert compiles the source and stores it as the next version of the
// template with the given slug, creating the template first when needed
// (template:write). A new version is a draft until it is published: Publish
// does it in the same call. A replay with the same idempotency key returns
// the same version.
func (s *Service) Upsert(ctx context.Context, principal model.Principal, in UpsertInput) (Saved, error) {
	if err := requireScope(principal, model.ScopeTemplateWrite); err != nil {
		return Saved{}, err
	}
	if in.Stream == model.StreamAll {
		in.Stream = model.StreamTransactional
	}
	if err := validateIdentity(in.Slug, in.Name, in.Stream); err != nil {
		return Saved{}, err
	}
	compiled, err := s.d.Compiler.Compile(ctx, in.Source)
	if err != nil {
		return Saved{}, translate(err)
	}
	var saved Saved
	hash := audit.RequestHash(principal.ActorID(), in.Slug, in.Name, string(in.Stream), in.Source.Subject, in.Source.MJML,
		in.Source.HTML, in.Source.Text, strconv.FormatBool(in.Publish))
	out, err := s.once.Run(ctx, principal.OrgID, OperationUpsert, in.IdempotencyKey, hash,
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if saved, err = s.save(ctx, tx, principal, &in, &compiled); err != nil {
				return "", nil, err
			}
			return string(saved.Version.ID), nil, nil
		})
	if err != nil {
		return Saved{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if out.Replayed {
		if saved, err = s.reload(ctx, principal.OrgID, model.TemplateVersionID(out.ResourceID)); err != nil {
			return Saved{}, err
		}
	}
	saved.Lint = s.lint(ctx, principal.OrgID, &saved.Template, &saved.Version, nil)
	return saved, nil
}

func validateIdentity(slug, name string, stream model.Stream) error {
	if err := model.ValidateTemplateSlug(slug); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if strings.TrimSpace(name) == "" || len(name) > model.MaxTemplateNameLength {
		return model.Invalid("name", "must be 1-200 bytes")
	}
	if !stream.Valid() {
		return model.Invalid("stream", "must be transactional or marketing")
	}
	return nil
}

func (s *Service) save(ctx context.Context, tx ports.Stores, principal model.Principal, in *UpsertInput, compiled *Compiled) (Saved, error) {
	template, err := s.templateForUpsert(ctx, tx, principal.OrgID, in)
	if err != nil {
		return Saved{}, err
	}
	versionUUID, err := s.d.IDs.NewUUID()
	if err != nil {
		return Saved{}, fmt.Errorf("template: new id: %w", err)
	}
	version, err := tx.Templates.AddTemplateVersion(ctx, principal.OrgID, model.TemplateVersion{
		ID: model.NewTemplateVersionID(versionUUID), OrgID: principal.OrgID, TemplateID: template.ID,
		Subject: compiled.Subject, MJMLSource: compiled.MJML, HTML: compiled.HTML, PlainText: compiled.Text,
		RequiredVars: compiled.RequiredVars, CreatedAt: s.d.Clock.Now(),
	})
	if err != nil {
		return Saved{}, fmt.Errorf("template: add version: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionUpsert}); err != nil {
		return Saved{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	if in.Publish {
		if template, err = tx.Templates.ActivateTemplateVersion(ctx, principal.OrgID, template.ID, version.Number); err != nil {
			return Saved{}, fmt.Errorf("template: publish: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionPublish}); err != nil {
			return Saved{}, err //nolint:wrapcheck // audit errors are already wrapped
		}
	}
	return Saved{Template: template, Version: version}, nil
}

// templateForUpsert returns the template of in.Slug, created when it does
// not exist and renamed when the name changed.
func (s *Service) templateForUpsert(ctx context.Context, tx ports.Stores, orgID model.OrgID, in *UpsertInput) (model.Template, error) {
	template, err := tx.Templates.GetTemplateBySlug(ctx, orgID, in.Slug)
	switch {
	case errors.Is(err, model.ErrNotFound):
		templateUUID, err := s.d.IDs.NewUUID()
		if err != nil {
			return model.Template{}, fmt.Errorf("template: new id: %w", err)
		}
		template = model.Template{
			ID: model.NewTemplateID(templateUUID), OrgID: orgID, Slug: in.Slug, Name: in.Name, Stream: in.Stream,
			CreatedAt: s.d.Clock.Now(),
		}
		if err := tx.Templates.CreateTemplate(ctx, orgID, template); err != nil {
			return model.Template{}, fmt.Errorf("template: create: %w", err)
		}
		return template, nil
	case err != nil:
		return model.Template{}, fmt.Errorf("template: lookup: %w", err)
	}
	if template.Stream != in.Stream {
		return model.Template{}, model.Invalid("stream", fmt.Sprintf("the template %q is a %s template and its stream cannot change", in.Slug, template.Stream))
	}
	if template.Name != in.Name {
		if template, err = tx.Templates.RenameTemplate(ctx, orgID, template.ID, in.Name); err != nil {
			return model.Template{}, fmt.Errorf("template: rename: %w", err)
		}
	}
	return template, nil
}

// reload reads a stored version and its template (idempotent replays).
func (s *Service) reload(ctx context.Context, orgID model.OrgID, id model.TemplateVersionID) (Saved, error) {
	version, err := s.d.Templates.GetTemplateVersionByID(ctx, orgID, id)
	if err != nil {
		return Saved{}, fmt.Errorf("template: replay: %w", err)
	}
	template, err := s.d.Templates.GetTemplate(ctx, orgID, version.TemplateID)
	if err != nil {
		return Saved{}, fmt.Errorf("template: replay: %w", err)
	}
	return Saved{Template: template, Version: version}, nil
}

// Detail is a template with one of its versions.
type Detail struct {
	// Template is the template.
	Template model.Template
	// Version is the requested version; nil when the template has none.
	Version *model.TemplateVersion
}

// Get returns a template of the caller's organization with a version
// (template:read). Version 0 means the published version, or the newest
// when nothing is published.
func (s *Service) Get(ctx context.Context, principal model.Principal, rawID string, number int) (Detail, error) {
	if err := requireScope(principal, model.ScopeTemplateRead); err != nil {
		return Detail{}, err
	}
	id, err := model.ParseTemplateID(rawID)
	if err != nil {
		return Detail{}, fmt.Errorf("template: %w", err)
	}
	template, err := s.d.Templates.GetTemplate(ctx, principal.OrgID, id)
	if err != nil {
		return Detail{}, notFound(err, "the template")
	}
	version, err := s.versionOf(ctx, principal.OrgID, &template, number)
	if err != nil {
		return Detail{}, err
	}
	return Detail{Template: template, Version: version}, nil
}

// versionOf resolves a version number (0: published, else newest).
func (s *Service) versionOf(ctx context.Context, orgID model.OrgID, template *model.Template, number int) (*model.TemplateVersion, error) {
	var (
		version model.TemplateVersion
		err     error
	)
	switch {
	case number < 0:
		return nil, model.Invalid("version", "must be 0 or a version number")
	case number > 0:
		version, err = s.d.Templates.GetTemplateVersion(ctx, orgID, template.ID, number)
	case template.ActiveVersionID != "":
		version, err = s.d.Templates.GetTemplateVersionByID(ctx, orgID, template.ActiveVersionID)
	default:
		var page model.Page[model.TemplateVersion]
		if page, err = s.d.Templates.ListTemplateVersions(ctx, orgID, template.ID, model.PageRequest{Size: 1}); err == nil {
			if len(page.Items) == 0 {
				return nil, nil //nolint:nilnil // a template without versions has no version
			}
			version = page.Items[0]
		}
	}
	if err != nil {
		return nil, notFound(err, "the template version")
	}
	return &version, nil
}

// List returns the organization's templates, newest first (template:read).
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.Template], error) {
	if err := requireScope(principal, model.ScopeTemplateRead); err != nil {
		return model.Page[model.Template]{}, err
	}
	out, err := s.d.Templates.ListTemplates(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.Template]{}, fmt.Errorf("template: list: %w", err)
	}
	return out, nil
}

// ListVersions returns a template's versions, newest first (template:read).
func (s *Service) ListVersions(ctx context.Context, principal model.Principal, rawID string, page model.PageRequest) (model.Page[model.TemplateVersion], error) {
	if err := requireScope(principal, model.ScopeTemplateRead); err != nil {
		return model.Page[model.TemplateVersion]{}, err
	}
	id, err := model.ParseTemplateID(rawID)
	if err != nil {
		return model.Page[model.TemplateVersion]{}, fmt.Errorf("template: %w", err)
	}
	out, err := s.d.Templates.ListTemplateVersions(ctx, principal.OrgID, id, page)
	if err != nil {
		return model.Page[model.TemplateVersion]{}, notFound(err, "the template")
	}
	return out, nil
}

// Delete deletes a template and its versions (template:write). The
// idempotency key is validated only: deleting twice reports not found.
func (s *Service) Delete(ctx context.Context, principal model.Principal, rawID, idempotencyKey string) error {
	if err := requireScope(principal, model.ScopeTemplateWrite); err != nil {
		return err
	}
	id, err := model.ParseTemplateID(rawID)
	if err != nil {
		return fmt.Errorf("template: %w", err)
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return fmt.Errorf("template: %w", err)
		}
	}
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.Templates.DeleteTemplate(ctx, principal.OrgID, id); err != nil {
			return notFound(err, "the template")
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
}

// Publish makes a version the one sends use (template:write). Publishing the
// active version again changes nothing, so the idempotency key is validated
// only.
func (s *Service) Publish(ctx context.Context, principal model.Principal, rawID string, number int, idempotencyKey string) (model.Template, error) {
	if err := requireScope(principal, model.ScopeTemplateWrite); err != nil {
		return model.Template{}, err
	}
	id, err := model.ParseTemplateID(rawID)
	if err != nil {
		return model.Template{}, fmt.Errorf("template: %w", err)
	}
	if number < 1 {
		return model.Template{}, model.Invalid("version", "must be a version number of the template")
	}
	if idempotencyKey != "" {
		if err := model.ValidateIdempotencyKey(idempotencyKey); err != nil {
			return model.Template{}, fmt.Errorf("template: %w", err)
		}
	}
	var published model.Template
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if published, err = tx.Templates.ActivateTemplateVersion(ctx, principal.OrgID, id, number); err != nil {
			return notFound(err, "the template version")
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionPublish}); err != nil {
			return err //nolint:wrapcheck // audit errors are already wrapped
		}
		return nil
	})
	if err != nil {
		return model.Template{}, err //nolint:wrapcheck // errors are wrapped inside
	}
	return published, nil
}

// Preview is a rendered version.
type Preview struct {
	// Rendered is the message the variables produce.
	Rendered Rendered
	// RequiredVars are the variables the version needs.
	RequiredVars []string
	// MissingVars are the required variables the request did not give;
	// the preview shows "[name]" in their place.
	MissingVars []string
	// Lint is the content lint of the rendered message; nil when the lint
	// is not configured or failed. Findings are warnings.
	Lint *policy.ContentReport
}

// PreviewInput selects a version and its variables.
type PreviewInput struct {
	// TemplateID is the template.
	TemplateID string
	// Version is the version number; 0 means the published version, or the
	// newest when nothing is published.
	Version int
	// Variables are the values to render with.
	Variables map[string]any
}

// Preview renders a stored version with the given variables and lints the
// result (template:read). Nothing is stored or sent. A required variable
// that is missing renders as "[name]" and is listed in MissingVars.
func (s *Service) Preview(ctx context.Context, principal model.Principal, in PreviewInput) (Preview, error) {
	detail, err := s.Get(ctx, principal, in.TemplateID, in.Version)
	if err != nil {
		return Preview{}, err
	}
	if detail.Version == nil {
		return Preview{}, model.Reject(reason.TemplateNotFound, "the template has no versions yet") //nolint:wrapcheck // a rejection is returned as is
	}
	return s.previewVersion(ctx, principal.OrgID, &detail.Template, detail.Version, in.Variables)
}

func (s *Service) previewVersion(ctx context.Context, orgID model.OrgID, template *model.Template, version *model.TemplateVersion, variables map[string]any) (Preview, error) {
	filled := Placeholders(version.RequiredVars, variables)
	rendered, err := s.d.Compiler.Render(ctx, contentOf(version), filled)
	if err != nil {
		return Preview{}, translate(err)
	}
	return Preview{
		Rendered: rendered, RequiredVars: version.RequiredVars, MissingVars: Missing(version.RequiredVars, variables),
		Lint: s.lint(ctx, orgID, template, version, &rendered),
	}, nil
}

func contentOf(version *model.TemplateVersion) Content {
	return Content{Subject: version.Subject, HTML: version.HTML, Text: version.PlainText}
}

// ValidateInput is a source to check without storing it.
type ValidateInput struct {
	// Stream is the stream the lint judges the content for; empty means
	// transactional.
	Stream model.Stream
	// Source is the template text.
	Source Source
	// Variables are the sample values to render with.
	Variables map[string]any
}

// Validated is the outcome of Validate.
type Validated struct {
	// Preview is the source rendered with the sample variables.
	Preview Preview
}

// Validate compiles a source, renders it with sample variables and lints
// the result, storing nothing (template:write, the scope of the
// templates.validate tool). A source that does not compile is
// TEMPLATE_INVALID; lint findings are warnings.
func (s *Service) Validate(ctx context.Context, principal model.Principal, in ValidateInput) (Validated, error) {
	if err := requireScope(principal, model.ScopeTemplateWrite); err != nil {
		return Validated{}, err
	}
	if in.Stream == model.StreamAll {
		in.Stream = model.StreamTransactional
	}
	if !in.Stream.Valid() {
		return Validated{}, model.Invalid("stream", "must be transactional or marketing")
	}
	compiled, err := s.d.Compiler.Compile(ctx, in.Source)
	if err != nil {
		return Validated{}, translate(err)
	}
	version := model.TemplateVersion{
		Subject: compiled.Subject, MJMLSource: compiled.MJML, HTML: compiled.HTML, PlainText: compiled.Text,
		RequiredVars: compiled.RequiredVars,
	}
	template := model.Template{Stream: in.Stream}
	preview, err := s.previewVersion(ctx, principal.OrgID, &template, &version, in.Variables)
	if err != nil {
		return Validated{}, err
	}
	return Validated{Preview: preview}, nil
}

// RenderForSend resolves the published version of the template with the
// given slug and renders it (the template_slug of a send). It is called by
// the message use case after that one authorized the caller for the stream,
// and its result goes through the normal policy gates. Errors:
// TEMPLATE_NOT_FOUND (no such slug, or nothing published),
// TEMPLATE_INVALID (a stream mismatch, or a render failure),
// TEMPLATE_VARIABLE_MISSING.
func (s *Service) RenderForSend(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string, variables map[string]any) (message.RenderedTemplate, error) {
	version, err := s.sendableVersion(ctx, orgID, stream, slug, variables)
	if err != nil {
		return message.RenderedTemplate{}, err
	}
	rendered, err := s.d.Compiler.Render(ctx, contentOf(&version), variables)
	if err != nil {
		return message.RenderedTemplate{}, translate(err)
	}
	return message.RenderedTemplate{Subject: rendered.Subject, Text: rendered.Text, HTML: rendered.HTML}, nil
}

// CheckSendable reports whether a send by template slug on stream with
// variables could render now: the template exists, has a published version,
// fits the stream and the variables cover what it needs. It renders nothing;
// schedules use it to refuse a payload at creation. The errors are those of
// RenderForSend.
func (s *Service) CheckSendable(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string, variables map[string]any) error {
	_, err := s.sendableVersion(ctx, orgID, stream, slug, variables)
	return err
}

// CheckPublished reports whether the template with that slug has a published
// version that fits stream, without looking at variables: campaigns use it
// when the variables come from each contact. The errors are those of
// CheckSendable.
func (s *Service) CheckPublished(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string) error {
	_, err := s.publishedVersion(ctx, orgID, stream, slug)
	return err
}

// sendableVersion returns the published version that a send by slug uses,
// after the checks that CheckSendable and RenderForSend share.
func (s *Service) sendableVersion(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string, variables map[string]any) (model.TemplateVersion, error) {
	version, err := s.publishedVersion(ctx, orgID, stream, slug)
	if err != nil {
		return model.TemplateVersion{}, err
	}
	if missing := Missing(version.RequiredVars, variables); len(missing) > 0 {
		return model.TemplateVersion{}, &model.RejectionError{
			Reason:   reason.TemplateVariableMissing,
			Message:  "the template needs these variables: " + strings.Join(missing, ", "),
			Metadata: map[string]string{"variables": strings.Join(missing, ",")},
		}
	}
	return version, nil
}

// publishedVersion returns the published version of the template with slug
// when the template fits stream.
func (s *Service) publishedVersion(ctx context.Context, orgID model.OrgID, stream model.Stream, slug string) (model.TemplateVersion, error) {
	template, err := s.d.Templates.GetTemplateBySlug(ctx, orgID, strings.ToLower(slug))
	if err != nil {
		return model.TemplateVersion{}, notFound(err, "the template")
	}
	if template.ActiveVersionID == "" {
		return model.TemplateVersion{}, model.Reject(reason.TemplateNotFound, "the template has no published version; publish one first") //nolint:wrapcheck // a rejection is returned as is
	}
	if template.Stream != stream {
		return model.TemplateVersion{}, model.Reject(reason.TemplateInvalid, //nolint:wrapcheck // a rejection is returned as is
			fmt.Sprintf("the template is a %s template and cannot be sent on the %s stream", template.Stream, stream))
	}
	version, err := s.d.Templates.GetTemplateVersionByID(ctx, orgID, template.ActiveVersionID)
	if err != nil {
		return model.TemplateVersion{}, notFound(err, "the published template version")
	}
	return version, nil
}

// lint scores a version rendered with placeholder variables (or the given
// rendering). It returns nil when the lint is not configured or fails: the
// lint is advice and must never block an edit.
func (s *Service) lint(ctx context.Context, orgID model.OrgID, template *model.Template, version *model.TemplateVersion, rendered *Rendered) *policy.ContentReport {
	if s.d.Lint == nil {
		return nil
	}
	if rendered == nil {
		out, err := s.d.Compiler.Render(ctx, contentOf(version), Placeholders(version.RequiredVars, nil))
		if err != nil {
			return nil
		}
		rendered = &out
	}
	messageUUID, err := s.d.IDs.NewUUID()
	if err != nil {
		return nil
	}
	raw, err := message.DraftMIME(template.Stream, rendered.Subject, rendered.Text, rendered.HTML, model.NewMessageID(messageUUID), s.d.Clock.Now())
	if err != nil {
		return nil
	}
	report, err := s.d.Lint.LintContent(ctx, orgID, raw)
	if err != nil {
		s.d.Logger.WarnContext(ctx, "template lint failed", "org_id", string(orgID), "error", err)
		return nil
	}
	return &report
}
