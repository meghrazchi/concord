package porttest

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newTemplate(t *testing.T, orgID model.OrgID, n int) model.Template {
	t.Helper()
	return model.Template{
		ID: model.NewTemplateID(newUUID(t)), OrgID: orgID, Slug: unique("tpl-"), Name: "Receipt",
		Stream: model.StreamTransactional, CreatedAt: at(n),
	}
}

func storedTemplate(ctx context.Context, t *testing.T, s ports.Stores, orgID model.OrgID, n int) model.Template {
	t.Helper()
	template := newTemplate(t, orgID, n)
	require.NoError(t, s.Templates.CreateTemplate(ctx, orgID, template))
	return template
}

func newTemplateVersion(t *testing.T, template *model.Template, n int) model.TemplateVersion {
	t.Helper()
	return model.TemplateVersion{
		ID: model.NewTemplateVersionID(newUUID(t)), OrgID: template.OrgID, TemplateID: template.ID,
		Subject: "Your receipt {{ order_id }}", MJMLSource: "<mjml></mjml>", HTML: "<p>Hello {{ name }}</p>",
		PlainText: "Hello {{ name }}", RequiredVars: []string{"name", "order_id"}, CreatedAt: at(n),
	}
}

// RunTemplateStoreSuite checks ports.TemplateStore.
func RunTemplateStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("templates", func(t *testing.T) { templateCases(t, newStores) })
	t.Run("versions", func(t *testing.T) { templateVersionCases(t, newStores) })
}

func templateCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("create, get, list, rename, delete", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		first := storedTemplate(ctx, t, stores, orgA.ID, 1)
		second := storedTemplate(ctx, t, stores, orgA.ID, 2)
		storedTemplate(ctx, t, stores, orgB.ID, 3)

		got, err := stores.Templates.GetTemplate(ctx, orgA.ID, first.ID)
		require.NoError(t, err)
		assert.Equal(t, first.Slug, got.Slug)
		assert.Equal(t, "Receipt", got.Name)
		assert.Equal(t, model.StreamTransactional, got.Stream)
		assert.Empty(t, got.ActiveVersionID, "nothing is published yet")
		assert.Zero(t, got.ActiveVersion)
		sameTime(t, first.CreatedAt, got.CreatedAt)

		bySlug, err := stores.Templates.GetTemplateBySlug(ctx, orgA.ID, first.Slug)
		require.NoError(t, err)
		assert.Equal(t, first.ID, bySlug.ID)
		_, err = stores.Templates.GetTemplateBySlug(ctx, orgB.ID, first.Slug)
		require.ErrorIs(t, err, model.ErrNotFound, "slugs are per organization")
		_, err = stores.Templates.GetTemplate(ctx, orgB.ID, first.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "org B cannot read org A's template")

		all := collect(t, 1, func(p model.PageRequest) (model.Page[model.Template], error) {
			return stores.Templates.ListTemplates(ctx, orgA.ID, p)
		})
		require.Len(t, all, 2)
		assert.Equal(t, second.ID, all[0].ID, "newest first")

		renamed, err := stores.Templates.RenameTemplate(ctx, orgA.ID, first.ID, "Order receipt")
		require.NoError(t, err)
		assert.Equal(t, "Order receipt", renamed.Name)
		_, err = stores.Templates.RenameTemplate(ctx, orgB.ID, first.ID, "Mine now")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Templates.RenameTemplate(ctx, orgA.ID, first.ID, "")
		require.ErrorIs(t, err, model.ErrInvalid)

		require.ErrorIs(t, stores.Templates.DeleteTemplate(ctx, orgB.ID, first.ID), model.ErrNotFound)
		require.NoError(t, stores.Templates.DeleteTemplate(ctx, orgA.ID, first.ID))
		require.ErrorIs(t, stores.Templates.DeleteTemplate(ctx, orgA.ID, first.ID), model.ErrNotFound)
		_, err = stores.Templates.GetTemplateBySlug(ctx, orgA.ID, first.Slug)
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("slugs are unique per organization and case-insensitive", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		first := newTemplate(t, orgA.ID, 1)
		first.Slug = "welcome"
		require.NoError(t, stores.Templates.CreateTemplate(ctx, orgA.ID, first))

		again := newTemplate(t, orgA.ID, 2)
		again.Slug = "welcome"
		require.ErrorIs(t, stores.Templates.CreateTemplate(ctx, orgA.ID, again), model.ErrConflict)

		other := newTemplate(t, orgB.ID, 3)
		other.Slug = "welcome"
		require.NoError(t, stores.Templates.CreateTemplate(ctx, orgB.ID, other), "another organization may use the slug")

		got, err := stores.Templates.GetTemplateBySlug(ctx, orgA.ID, "WELCOME")
		require.NoError(t, err)
		assert.Equal(t, first.ID, got.ID)
	})

	t.Run("create validation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		checkTenantArgument(t, orgA.ID, orgB.ID, func(tenant model.OrgID) error {
			return stores.Templates.CreateTemplate(ctx, tenant, newTemplate(t, orgA.ID, 1))
		})
		for name, edit := range map[string]func(*model.Template){
			"empty slug":        func(x *model.Template) { x.Slug = "" },
			"upper-case slug":   func(x *model.Template) { x.Slug = "Welcome" },
			"slug with a space": func(x *model.Template) { x.Slug = "a b" },
			"empty name":        func(x *model.Template) { x.Name = "" },
			"no stream":         func(x *model.Template) { x.Stream = model.StreamAll },
			"no id":             func(x *model.Template) { x.ID = "" },
		} {
			template := newTemplate(t, orgA.ID, 1)
			edit(&template)
			require.ErrorIs(t, stores.Templates.CreateTemplate(ctx, orgA.ID, template), model.ErrInvalid, name)
		}
		require.ErrorIs(t, stores.Templates.CreateTemplate(ctx, missingOrg(t), newTemplate(t, orgA.ID, 1)), model.ErrInvalid)
	})

	t.Run("an organization has a bounded number of templates", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		for i := range ports.MaxTemplates {
			storedTemplate(ctx, t, stores, org.ID, i)
		}
		require.ErrorIs(t, stores.Templates.CreateTemplate(ctx, org.ID, newTemplate(t, org.ID, 0)), model.ErrInvalid)
	})
}

func templateVersionCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("add, get, list and activate", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		template := storedTemplate(ctx, t, stores, orgA.ID, 1)

		first, err := stores.Templates.AddTemplateVersion(ctx, orgA.ID, newTemplateVersion(t, &template, 10))
		require.NoError(t, err)
		second, err := stores.Templates.AddTemplateVersion(ctx, orgA.ID, newTemplateVersion(t, &template, 11))
		require.NoError(t, err)
		assert.Equal(t, 1, first.Number)
		assert.Equal(t, 2, second.Number, "numbers count up")

		got, err := stores.Templates.GetTemplateVersion(ctx, orgA.ID, template.ID, 1)
		require.NoError(t, err)
		assert.Equal(t, first.ID, got.ID)
		assert.Equal(t, "Your receipt {{ order_id }}", got.Subject)
		assert.Equal(t, "<mjml></mjml>", got.MJMLSource)
		assert.Equal(t, "<p>Hello {{ name }}</p>", got.HTML)
		assert.Equal(t, "Hello {{ name }}", got.PlainText)
		assert.Equal(t, []string{"name", "order_id"}, got.RequiredVars)
		sameTime(t, at(10), got.CreatedAt)

		byID, err := stores.Templates.GetTemplateVersionByID(ctx, orgA.ID, second.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, byID.Number)

		_, err = stores.Templates.GetTemplateVersion(ctx, orgA.ID, template.ID, 3)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Templates.GetTemplateVersion(ctx, orgB.ID, template.ID, 1)
		require.ErrorIs(t, err, model.ErrNotFound, "org B cannot read org A's version")
		_, err = stores.Templates.GetTemplateVersionByID(ctx, orgB.ID, first.ID)
		require.ErrorIs(t, err, model.ErrNotFound)

		versions := collect(t, 1, func(p model.PageRequest) (model.Page[model.TemplateVersion], error) {
			return stores.Templates.ListTemplateVersions(ctx, orgA.ID, template.ID, p)
		})
		require.Len(t, versions, 2)
		assert.Equal(t, 2, versions[0].Number, "newest first")
		_, err = stores.Templates.ListTemplateVersions(ctx, orgB.ID, template.ID, model.PageRequest{})
		require.ErrorIs(t, err, model.ErrNotFound)

		active, err := stores.Templates.ActivateTemplateVersion(ctx, orgA.ID, template.ID, 1)
		require.NoError(t, err)
		assert.Equal(t, first.ID, active.ActiveVersionID)
		assert.Equal(t, 1, active.ActiveVersion)
		active, err = stores.Templates.ActivateTemplateVersion(ctx, orgA.ID, template.ID, 2)
		require.NoError(t, err)
		assert.Equal(t, 2, active.ActiveVersion, "publishing again moves the active version")
		fetched, err := stores.Templates.GetTemplateBySlug(ctx, orgA.ID, template.Slug)
		require.NoError(t, err)
		assert.Equal(t, second.ID, fetched.ActiveVersionID)

		_, err = stores.Templates.ActivateTemplateVersion(ctx, orgA.ID, template.ID, 9)
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = stores.Templates.ActivateTemplateVersion(ctx, orgB.ID, template.ID, 1)
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("a version with no variables reads back an empty list", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		template := storedTemplate(ctx, t, stores, org.ID, 1)
		version := newTemplateVersion(t, &template, 2)
		version.RequiredVars, version.MJMLSource = nil, ""
		added, err := stores.Templates.AddTemplateVersion(ctx, org.ID, version)
		require.NoError(t, err)
		got, err := stores.Templates.GetTemplateVersionByID(ctx, org.ID, added.ID)
		require.NoError(t, err)
		assert.Empty(t, got.RequiredVars)
		assert.Empty(t, got.MJMLSource)
	})

	t.Run("add validation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		template := storedTemplate(ctx, t, stores, orgA.ID, 1)
		checkTenantArgument(t, orgA.ID, orgB.ID, func(tenant model.OrgID) error {
			if _, err := stores.Templates.AddTemplateVersion(ctx, tenant, newTemplateVersion(t, &template, 2)); err != nil {
				return fmt.Errorf("add a version: %w", err)
			}
			return nil
		})
		empty := newTemplateVersion(t, &template, 3)
		empty.HTML = ""
		_, err := stores.Templates.AddTemplateVersion(ctx, orgA.ID, empty)
		require.ErrorIs(t, err, model.ErrInvalid, "the compiled HTML is required")

		stranger := model.Template{ID: model.NewTemplateID(newUUID(t)), OrgID: orgA.ID}
		_, err = stores.Templates.AddTemplateVersion(ctx, orgA.ID, newTemplateVersion(t, &stranger, 4))
		require.ErrorIs(t, err, model.ErrNotFound, "the template must exist")

		otherTemplate := storedTemplate(ctx, t, stores, orgB.ID, 5)
		foreign := newTemplateVersion(t, &otherTemplate, 6)
		foreign.OrgID = orgA.ID
		_, err = stores.Templates.AddTemplateVersion(ctx, orgA.ID, foreign)
		require.ErrorIs(t, err, model.ErrNotFound, "org A cannot add a version to org B's template")
	})

	t.Run("deleting a template deletes its versions", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		template := storedTemplate(ctx, t, stores, org.ID, 1)
		version, err := stores.Templates.AddTemplateVersion(ctx, org.ID, newTemplateVersion(t, &template, 2))
		require.NoError(t, err)
		require.NoError(t, stores.Templates.DeleteTemplate(ctx, org.ID, template.ID))
		_, err = stores.Templates.GetTemplateVersionByID(ctx, org.ID, version.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("concurrent adds get distinct numbers", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		template := storedTemplate(ctx, t, stores, org.ID, 1)
		const writers = 8
		numbers := make(chan int, writers)
		var wg sync.WaitGroup
		for i := range writers {
			version := newTemplateVersion(t, &template, 10+i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				added, err := stores.Templates.AddTemplateVersion(ctx, org.ID, version)
				assert.NoError(t, err)
				numbers <- added.Number
			}()
		}
		wg.Wait()
		close(numbers)
		seen := map[int]bool{}
		for n := range numbers {
			seen[n] = true
		}
		assert.Len(t, seen, writers, "no number is handed out twice")
	})
}
