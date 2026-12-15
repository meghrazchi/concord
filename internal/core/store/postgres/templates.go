//nolint:wrapcheck // storedb errors are returned to tenantCall, which translates them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func templateKey(orgID model.OrgID, id model.TemplateID) (org, template uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if template, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("template")
	}
	return org, template, nil
}

// toTemplate converts the columns every template query returns.
func toTemplate(id, org uuid.UUID, slug, name, stream string, activeID *uuid.UUID, createdAt time.Time, activeNumber int32) model.Template {
	t := model.Template{
		ID: model.NewTemplateID(model.UUID(id)), OrgID: toOrgID(org), Slug: slug, Name: name, Stream: model.Stream(stream),
		ActiveVersion: int(activeNumber), CreatedAt: utc(createdAt),
	}
	if activeID != nil {
		t.ActiveVersionID = model.NewTemplateVersionID(model.UUID(*activeID))
	}
	return t
}

func toTemplateVersion(r *storedb.TemplateVersion) model.TemplateVersion {
	return model.TemplateVersion{
		ID: model.NewTemplateVersionID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID),
		TemplateID: model.NewTemplateID(model.UUID(r.TemplateID)), Number: int(r.VersionNum),
		Subject: r.SubjectLiquid, MJMLSource: derefString(r.MjmlSource), HTML: r.CompiledHtml, PlainText: r.PlainText,
		RequiredVars: append([]string{}, r.RequiredVars...), CreatedAt: utc(r.CreatedAt),
	}
}

// CreateTemplate implements ports.TemplateStore. A per-organization
// advisory lock, held until the transaction ends, makes the count and the
// insert atomic against concurrent creates.
func (v *view) CreateTemplate(ctx context.Context, orgID model.OrgID, template model.Template) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckTemplate(orgID, &template); err != nil {
		return err
	}
	org, id, err := templateKey(orgID, template.ID)
	if err != nil {
		return model.Invalid("id", "malformed template id")
	}
	return v.tenantCall(ctx, "create template", orgID, true, func(queries *storedb.Queries) error {
		if err := queries.LockOrgTemplates(ctx, "concord.templates:"+org.String()); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		n, err := queries.CountTemplates(ctx, org)
		if err != nil {
			return fmt.Errorf("count: %w", err)
		}
		if n >= ports.MaxTemplates {
			return model.Invalid("slug", fmt.Sprintf("the organization already has the maximum of %d templates; delete one first", ports.MaxTemplates))
		}
		return queries.CreateTemplate(ctx, storedb.CreateTemplateParams{
			ID: id, OrgID: org, Slug: template.Slug, Name: template.Name, Stream: string(template.Stream), CreatedAt: template.CreatedAt,
		})
	})
}

// GetTemplate implements ports.TemplateStore.
func (v *view) GetTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) (model.Template, error) {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return model.Template{}, err
	}
	var row storedb.GetTemplateRow
	err = v.tenantCall(ctx, "get template", orgID, false, func(queries *storedb.Queries) error {
		row, err = queries.GetTemplate(ctx, storedb.GetTemplateParams{OrgID: org, ID: template})
		return err
	})
	if err != nil {
		return model.Template{}, err
	}
	return toTemplate(row.ID, row.OrgID, row.Slug, row.Name, row.Stream, row.ActiveVersionID, row.CreatedAt, row.ActiveVersion), nil
}

// GetTemplateBySlug implements ports.TemplateStore.
func (v *view) GetTemplateBySlug(ctx context.Context, orgID model.OrgID, slug string) (model.Template, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Template{}, err
	}
	var row storedb.GetTemplateBySlugRow
	err = v.tenantCall(ctx, "get template by slug", orgID, false, func(queries *storedb.Queries) error {
		row, err = queries.GetTemplateBySlug(ctx, storedb.GetTemplateBySlugParams{OrgID: org, Slug: slug})
		return err
	})
	if err != nil {
		return model.Template{}, err
	}
	return toTemplate(row.ID, row.OrgID, row.Slug, row.Name, row.Stream, row.ActiveVersionID, row.CreatedAt, row.ActiveVersion), nil
}

// ListTemplates implements ports.TemplateStore.
func (v *view) ListTemplates(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Template], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.Template]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.Template]{}, err
	}
	var rows []storedb.ListTemplatesRow
	err = v.tenantCall(ctx, "list templates", orgID, false, func(queries *storedb.Queries) error {
		rows, err = queries.ListTemplates(ctx, storedb.ListTemplatesParams{
			OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.Template]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.ListTemplatesRow) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.ListTemplatesRow) model.Template {
			return toTemplate(r.ID, r.OrgID, r.Slug, r.Name, r.Stream, r.ActiveVersionID, r.CreatedAt, r.ActiveVersion)
		}), nil
}

// RenameTemplate implements ports.TemplateStore.
func (v *view) RenameTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID, name string) (model.Template, error) {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return model.Template{}, err
	}
	if name == "" || len(name) > model.MaxTemplateNameLength {
		return model.Template{}, model.Invalid("name", "must be 1-200 bytes")
	}
	err = v.tenantCall(ctx, "rename template", orgID, true, func(queries *storedb.Queries) error {
		n, err := queries.RenameTemplate(ctx, storedb.RenameTemplateParams{OrgID: org, ID: template, Name: name})
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("template")
		}
		return nil
	})
	if err != nil {
		return model.Template{}, err
	}
	return v.GetTemplate(ctx, orgID, id)
}

// DeleteTemplate implements ports.TemplateStore.
func (v *view) DeleteTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) error {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete template", orgID, true, func(queries *storedb.Queries) error {
		n, err := queries.DeleteTemplate(ctx, storedb.DeleteTemplateParams{OrgID: org, ID: template})
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("template")
		}
		return nil
	})
}

// AddTemplateVersion implements ports.TemplateStore. The template row is
// locked until the transaction ends, so concurrent adds get consecutive
// numbers.
func (v *view) AddTemplateVersion(ctx context.Context, orgID model.OrgID, version model.TemplateVersion) (model.TemplateVersion, error) {
	if err := v.scope(orgID); err != nil {
		return model.TemplateVersion{}, err
	}
	if err := model.CheckTemplateVersion(orgID, &version); err != nil {
		return model.TemplateVersion{}, err
	}
	org, template, err := templateKey(orgID, version.TemplateID)
	if err != nil {
		return model.TemplateVersion{}, err
	}
	id, err := fromModel(version.ID.UUID())
	if err != nil {
		return model.TemplateVersion{}, model.Invalid("id", "malformed version id")
	}
	stored := version
	err = v.tenantCall(ctx, "add template version", orgID, true, func(queries *storedb.Queries) error {
		if _, err := queries.LockTemplate(ctx, storedb.LockTemplateParams{OrgID: org, ID: template}); err != nil {
			return err
		}
		next, err := queries.NextTemplateVersion(ctx, storedb.NextTemplateVersionParams{OrgID: org, TemplateID: template})
		if err != nil {
			return err
		}
		if next.VersionCount >= ports.MaxTemplateVersions {
			return model.Invalid("template_id", fmt.Sprintf("the template already has the maximum of %d versions", ports.MaxTemplateVersions))
		}
		stored.Number = int(next.NextNumber)
		required := version.RequiredVars
		if required == nil {
			required = []string{}
		}
		return queries.CreateTemplateVersion(ctx, storedb.CreateTemplateVersionParams{
			ID: id, OrgID: org, TemplateID: template, VersionNum: next.NextNumber, SubjectLiquid: version.Subject,
			MjmlSource: nullString(version.MJMLSource), CompiledHtml: version.HTML, PlainText: version.PlainText,
			RequiredVars: required, CreatedAt: version.CreatedAt,
		})
	})
	if err != nil {
		return model.TemplateVersion{}, err
	}
	return stored, nil
}

// GetTemplateVersion implements ports.TemplateStore.
func (v *view) GetTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.TemplateVersion, error) {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return model.TemplateVersion{}, err
	}
	if number < 1 || number > ports.MaxTemplateVersions {
		return model.TemplateVersion{}, notFound("template version")
	}
	var row storedb.TemplateVersion
	err = v.tenantCall(ctx, "get template version", orgID, false, func(queries *storedb.Queries) error {
		row, err = queries.GetTemplateVersion(ctx, storedb.GetTemplateVersionParams{OrgID: org, TemplateID: template, VersionNum: int32(number)}) //nolint:gosec // G115: bounded above
		return err
	})
	if err != nil {
		return model.TemplateVersion{}, err
	}
	return toTemplateVersion(&row), nil
}

// GetTemplateVersionByID implements ports.TemplateStore.
func (v *view) GetTemplateVersionByID(ctx context.Context, orgID model.OrgID, id model.TemplateVersionID) (model.TemplateVersion, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.TemplateVersion{}, err
	}
	version, err := fromModel(id.UUID())
	if err != nil {
		return model.TemplateVersion{}, notFound("template version")
	}
	var row storedb.TemplateVersion
	err = v.tenantCall(ctx, "get template version", orgID, false, func(queries *storedb.Queries) error {
		row, err = queries.GetTemplateVersionByID(ctx, storedb.GetTemplateVersionByIDParams{OrgID: org, ID: version})
		return err
	})
	if err != nil {
		return model.TemplateVersion{}, err
	}
	return toTemplateVersion(&row), nil
}

// ListTemplateVersions implements ports.TemplateStore.
func (v *view) ListTemplateVersions(ctx context.Context, orgID model.OrgID, id model.TemplateID, page model.PageRequest) (model.Page[model.TemplateVersion], error) {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return model.Page[model.TemplateVersion]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.TemplateVersion]{}, err
	}
	var rows []storedb.TemplateVersion
	err = v.tenantCall(ctx, "list template versions", orgID, false, func(queries *storedb.Queries) error {
		if _, err := queries.GetTemplate(ctx, storedb.GetTemplateParams{OrgID: org, ID: template}); err != nil {
			return err
		}
		rows, err = queries.ListTemplateVersions(ctx, storedb.ListTemplateVersionsParams{
			OrgID: org, TemplateID: template, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.TemplateVersion]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.TemplateVersion) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.TemplateVersion) model.TemplateVersion { return toTemplateVersion(&r) }), nil
}

// ActivateTemplateVersion implements ports.TemplateStore.
func (v *view) ActivateTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.Template, error) {
	org, template, err := templateKey(orgID, id)
	if err != nil {
		return model.Template{}, err
	}
	if number < 1 || number > ports.MaxTemplateVersions {
		return model.Template{}, notFound("template version")
	}
	err = v.tenantCall(ctx, "activate template version", orgID, true, func(queries *storedb.Queries) error {
		n, err := queries.ActivateTemplateVersion(ctx, storedb.ActivateTemplateVersionParams{OrgID: org, ID: template, VersionNum: int32(number)}) //nolint:gosec // G115: bounded above
		if err != nil {
			return err
		}
		if n == 0 {
			return notFound("template version")
		}
		return nil
	})
	if err != nil {
		return model.Template{}, err
	}
	return v.GetTemplate(ctx, orgID, id)
}
