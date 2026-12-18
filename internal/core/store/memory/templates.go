package memory

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// slugKey is a template's unique handle: slugs are case-insensitive and
// unique per organization.
type slugKey struct {
	org  model.OrgID
	slug string
}

// templateTables holds the templates and their versions. Values are never
// changed in place (updates store a new value) and version slices are
// copied on the way in and out, so a shallow clone is a copy.
type templateTables struct {
	templates map[model.TemplateID]model.Template
	slugs     map[slugKey]model.TemplateID
	versions  map[model.TemplateVersionID]model.TemplateVersion
}

func newTemplateTables() templateTables {
	return templateTables{
		templates: map[model.TemplateID]model.Template{},
		slugs:     map[slugKey]model.TemplateID{},
		versions:  map[model.TemplateVersionID]model.TemplateVersion{},
	}
}

func (t *templateTables) clone() templateTables {
	return templateTables{
		templates: maps.Clone(t.templates),
		slugs:     maps.Clone(t.slugs),
		versions:  maps.Clone(t.versions),
	}
}

// removeOrganization deletes every template row of an organization, like
// ON DELETE CASCADE does.
func (t *templateTables) removeOrganization(id model.OrgID) {
	for templateID := range t.templates {
		if t.templates[templateID].OrgID == id {
			t.remove(templateID)
		}
	}
}

// remove deletes a template and its versions.
func (t *templateTables) remove(id model.TemplateID) {
	template, ok := t.templates[id]
	if !ok {
		return
	}
	delete(t.slugs, slugKey{org: template.OrgID, slug: fold(template.Slug)})
	delete(t.templates, id)
	for versionID := range t.versions {
		if t.versions[versionID].TemplateID == id {
			delete(t.versions, versionID)
		}
	}
}

func cloneTemplateVersion(v model.TemplateVersion) model.TemplateVersion {
	v.RequiredVars = slices.Clone(v.RequiredVars)
	if v.RequiredVars == nil {
		v.RequiredVars = []string{}
	}
	return v
}

// template returns the template with its active version number. It must be
// called with s.mu held.
func (s *view) template(orgID model.OrgID, id model.TemplateID) (model.Template, error) {
	t, ok := s.templates.templates[id]
	if !ok || t.OrgID != orgID {
		return model.Template{}, notFound("template")
	}
	if t.ActiveVersionID != "" {
		t.ActiveVersion = s.templates.versions[t.ActiveVersionID].Number
	}
	return t, nil
}

// CreateTemplate implements ports.TemplateStore.
func (s *view) CreateTemplate(ctx context.Context, orgID model.OrgID, template model.Template) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckTemplate(orgID, &template); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	key := slugKey{org: orgID, slug: fold(template.Slug)}
	if _, taken := s.templates.slugs[key]; taken {
		return conflict("template slug")
	}
	if _, dup := s.templates.templates[template.ID]; dup {
		return conflict("template id")
	}
	count := 0
	for id := range s.templates.templates {
		if s.templates.templates[id].OrgID == orgID {
			count++
		}
	}
	if count >= ports.MaxTemplates {
		return fmt.Errorf("memory: %w", model.Invalid("slug", fmt.Sprintf("the organization already has the maximum of %d templates; delete one first", ports.MaxTemplates)))
	}
	template.ActiveVersionID, template.ActiveVersion = "", 0
	s.templates.templates[template.ID] = template
	s.templates.slugs[key] = template.ID
	return nil
}

// GetTemplate implements ports.TemplateStore.
func (s *view) GetTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) (model.Template, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Template{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.template(orgID, id)
}

// GetTemplateBySlug implements ports.TemplateStore.
func (s *view) GetTemplateBySlug(ctx context.Context, orgID model.OrgID, slug string) (model.Template, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Template{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.templates.slugs[slugKey{org: orgID, slug: fold(slug)}]
	if !ok {
		return model.Template{}, notFound("template")
	}
	return s.template(orgID, id)
}

func templateSortKey(t model.Template) sortKey { return sortKey{t.CreatedAt, string(t.ID)} }

// ListTemplates implements ports.TemplateStore.
func (s *view) ListTemplates(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Template], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.Template]{}, err
	}
	s.mu.RLock()
	var items []model.Template
	for id := range s.templates.templates {
		if t, err := s.template(orgID, id); err == nil {
			items = append(items, t)
		}
	}
	s.mu.RUnlock()
	return paginate(items, templateSortKey, true, page)
}

// RenameTemplate implements ports.TemplateStore.
func (s *view) RenameTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID, name string) (model.Template, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Template{}, err
	}
	if name == "" || len(name) > model.MaxTemplateNameLength {
		return model.Template{}, fmt.Errorf("memory: %w", model.Invalid("name", "must be 1-200 bytes"))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.template(orgID, id)
	if err != nil {
		return model.Template{}, err
	}
	stored := s.templates.templates[id]
	stored.Name = name
	s.templates.templates[id] = stored
	t.Name = name
	return t, nil
}

// DeleteTemplate implements ports.TemplateStore.
func (s *view) DeleteTemplate(ctx context.Context, orgID model.OrgID, id model.TemplateID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.template(orgID, id); err != nil {
		return err
	}
	s.templates.remove(id)
	return nil
}

// AddTemplateVersion implements ports.TemplateStore.
func (s *view) AddTemplateVersion(ctx context.Context, orgID model.OrgID, version model.TemplateVersion) (model.TemplateVersion, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.TemplateVersion{}, err
	}
	if err := model.CheckTemplateVersion(orgID, &version); err != nil {
		return model.TemplateVersion{}, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.template(orgID, version.TemplateID); err != nil {
		return model.TemplateVersion{}, err
	}
	if _, dup := s.templates.versions[version.ID]; dup {
		return model.TemplateVersion{}, conflict("template version id")
	}
	highest, count := 0, 0
	for id := range s.templates.versions {
		if existing := s.templates.versions[id]; existing.TemplateID == version.TemplateID {
			highest = max(highest, existing.Number)
			count++
		}
	}
	if count >= ports.MaxTemplateVersions {
		return model.TemplateVersion{}, fmt.Errorf("memory: %w", model.Invalid("template_id", fmt.Sprintf("the template already has the maximum of %d versions", ports.MaxTemplateVersions)))
	}
	version.Number = highest + 1
	version = cloneTemplateVersion(version)
	s.templates.versions[version.ID] = version
	return cloneTemplateVersion(version), nil
}

// GetTemplateVersion implements ports.TemplateStore.
func (s *view) GetTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.TemplateVersion, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.TemplateVersion{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for versionID := range s.templates.versions {
		if v := s.templates.versions[versionID]; v.OrgID == orgID && v.TemplateID == id && v.Number == number {
			return cloneTemplateVersion(v), nil
		}
	}
	return model.TemplateVersion{}, notFound("template version")
}

// GetTemplateVersionByID implements ports.TemplateStore.
func (s *view) GetTemplateVersionByID(ctx context.Context, orgID model.OrgID, id model.TemplateVersionID) (model.TemplateVersion, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.TemplateVersion{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.templates.versions[id]
	if !ok || v.OrgID != orgID {
		return model.TemplateVersion{}, notFound("template version")
	}
	return cloneTemplateVersion(v), nil
}

func templateVersionSortKey(v model.TemplateVersion) sortKey {
	return sortKey{v.CreatedAt, string(v.ID)}
}

// ListTemplateVersions implements ports.TemplateStore.
func (s *view) ListTemplateVersions(ctx context.Context, orgID model.OrgID, id model.TemplateID, page model.PageRequest) (model.Page[model.TemplateVersion], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.TemplateVersion]{}, err
	}
	s.mu.RLock()
	if _, err := s.template(orgID, id); err != nil {
		s.mu.RUnlock()
		return model.Page[model.TemplateVersion]{}, err
	}
	var items []model.TemplateVersion
	for versionID := range s.templates.versions {
		if v := s.templates.versions[versionID]; v.OrgID == orgID && v.TemplateID == id {
			items = append(items, cloneTemplateVersion(v))
		}
	}
	s.mu.RUnlock()
	return paginate(items, templateVersionSortKey, true, page)
}

// ActivateTemplateVersion implements ports.TemplateStore.
func (s *view) ActivateTemplateVersion(ctx context.Context, orgID model.OrgID, id model.TemplateID, number int) (model.Template, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Template{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.template(orgID, id); err != nil {
		return model.Template{}, err
	}
	for versionID := range s.templates.versions {
		if v := s.templates.versions[versionID]; v.OrgID == orgID && v.TemplateID == id && v.Number == number {
			stored := s.templates.templates[id]
			stored.ActiveVersionID = v.ID
			s.templates.templates[id] = stored
			return s.template(orgID, id)
		}
	}
	return model.Template{}, notFound("template version")
}
