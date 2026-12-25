package template

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func requireReason(t *testing.T, err error, want reason.Reason) *model.RejectionError {
	t.Helper()
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, want, rejection.Reason, rejection.Message)
	return rejection
}

func TestNewRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{})
	require.Error(t, err)
}

func TestUpsertCreatesTheTemplateAndItsFirstVersion(t *testing.T) {
	t.Parallel()
	env := newFixture(t)

	saved := env.upsert(env.devA, receipt())

	assert.Equal(t, "receipt", saved.Template.Slug)
	assert.Equal(t, "Receipt", saved.Template.Name)
	assert.Equal(t, model.StreamTransactional, saved.Template.Stream)
	assert.Empty(t, saved.Template.ActiveVersionID, "a new version is a draft")
	assert.Equal(t, 1, saved.Version.Number)
	assert.Equal(t, "Receipt {{ order_id }}", saved.Version.Subject)
	assert.Equal(t, []string{"name", "order_id", "total"}, saved.Version.RequiredVars)
	assert.Equal(t, "Hi {{ name }}, total {{ total }}\n", saved.Version.PlainText, "plain text is generated")
	require.NotNil(t, saved.Lint)
	assert.InDelta(t, 3, saved.Lint.Score, 0.001)
	assert.Contains(t, string(env.linter.last), "[name]", "the lint sees the placeholders")
	assert.Equal(t, []string{ActionUpsert}, env.auditActions(env.orgA))
}

func TestUpsertAddsVersionsToAnExistingTemplate(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	first := env.upsert(env.devA, receipt())
	env.clock.Advance(time.Minute)
	next := receipt()
	next.Name = "Order receipt"
	next.Source.HTML = "<p>Hello {{ name }}</p>"

	second := env.upsert(env.devA, next)

	assert.Equal(t, first.Template.ID, second.Template.ID, "the slug identifies the template")
	assert.Equal(t, 2, second.Version.Number)
	assert.Equal(t, "Order receipt", second.Template.Name, "the name follows the latest upsert")
	assert.Equal(t, []string{"name", "order_id"}, second.Version.RequiredVars)
}

func TestUpsertPublishesWhenAsked(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Publish = true

	saved := env.upsert(env.devA, in)

	assert.Equal(t, saved.Version.ID, saved.Template.ActiveVersionID)
	assert.Equal(t, 1, saved.Template.ActiveVersion)
	assert.ElementsMatch(t, []string{ActionUpsert, ActionPublish}, env.auditActions(env.orgA))
}

func TestUpsertCompilesMJML(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Source = Source{Subject: "Hi", MJML: "<mjml>Hi {{ name }}</mjml>"}

	saved := env.upsert(env.devA, in)

	assert.Equal(t, "<mjml>Hi {{ name }}</mjml>", saved.Version.MJMLSource)
	assert.Contains(t, saved.Version.HTML, "<table>")
	assert.Equal(t, 1, env.mjml.calls)
}

func TestUpsertIsIdempotent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.IdempotencyKey = "upsert-1"
	first := env.upsert(env.devA, in)

	again := env.upsert(env.devA, in)

	assert.Equal(t, first.Version.ID, again.Version.ID, "the replay returns the same version")
	assert.Equal(t, 1, again.Version.Number)
	versions, err := env.svc.ListVersions(t.Context(), env.devA, string(first.Template.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, versions.Items, 1, "no second version")

	changed := in
	changed.Source.Subject = "Another {{ x }}"
	_, err = env.svc.Upsert(t.Context(), env.devA, changed)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "the same key with another body")
}

func TestUpsertRefuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		edit  func(in *UpsertInput)
		check func(t *testing.T, err error)
	}{
		{"a bad slug", func(in *UpsertInput) { in.Slug = "Bad Slug" }, func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, model.ErrInvalid) }},
		{"an empty name", func(in *UpsertInput) { in.Name = " " }, func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, model.ErrInvalid) }},
		{"a name over 200 bytes", func(in *UpsertInput) { in.Name = strings.Repeat("n", 201) }, func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, model.ErrInvalid) }},
		{"an unknown stream", func(in *UpsertInput) { in.Stream = "bulk" }, func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, model.ErrInvalid) }},
		{"a template that does not compile", func(in *UpsertInput) { in.Source.HTML = "{% if %}" }, func(t *testing.T, err error) { t.Helper(); requireReason(t, err, reason.TemplateInvalid) }},
		{"both MJML and HTML", func(in *UpsertInput) { in.Source.MJML = "<mjml></mjml>" }, func(t *testing.T, err error) { t.Helper(); requireReason(t, err, reason.TemplateInvalid) }},
		{"a bad idempotency key", func(in *UpsertInput) { in.IdempotencyKey = "bad key\n" }, func(t *testing.T, err error) { t.Helper(); require.ErrorIs(t, err, model.ErrInvalid) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t)
			in := receipt()
			tc.edit(&in)
			_, err := env.svc.Upsert(t.Context(), env.devA, in)
			require.Error(t, err)
			tc.check(t, err)
			page, listErr := env.svc.List(t.Context(), env.devA, model.PageRequest{})
			require.NoError(t, listErr)
			assert.Empty(t, page.Items, "nothing was stored")
		})
	}
}

func TestUpsertDefaultsTheStreamToTransactional(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Stream = model.StreamAll

	assert.Equal(t, model.StreamTransactional, env.upsert(env.devA, in).Template.Stream)
}

func TestUpsertCannotChangeTheStream(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.upsert(env.devA, receipt())
	in := receipt()
	in.Stream = model.StreamMarketing

	_, err := env.svc.Upsert(t.Context(), env.devA, in)

	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Contains(t, err.Error(), "stream")
}

func TestUpsertWithoutTheLintStillWorks(t *testing.T) {
	t.Parallel()
	env := newFixture(t, func(d *Deps) { d.Lint = nil })

	saved := env.upsert(env.devA, receipt())

	assert.Nil(t, saved.Lint)
}

func TestTheLintNeverBlocksAnEdit(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.linter.err = errBoom

	saved := env.upsert(env.devA, receipt())

	assert.Nil(t, saved.Lint, "a failing lint is absent, not an error")
	assert.Equal(t, 1, saved.Version.Number)
}

func TestScopesAndTenancy(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	saved := env.upsert(env.devA, receipt())
	id := string(saved.Template.ID)
	readOnly := env.devA
	readOnly.Scopes = []model.Scope{model.ScopeTemplateRead}
	writeOnly := env.devA
	writeOnly.Scopes = []model.Scope{model.ScopeTemplateWrite}
	anonymous := model.Principal{Scopes: []model.Scope{model.ScopeTemplateRead, model.ScopeTemplateWrite}}
	ctx := t.Context()

	_, err := env.svc.Upsert(ctx, readOnly, receipt())
	require.ErrorIs(t, err, model.ErrPermissionDenied, "upsert needs template:write")
	_, err = env.svc.Publish(ctx, readOnly, id, 1, "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	require.ErrorIs(t, env.svc.Delete(ctx, readOnly, id, ""), model.ErrPermissionDenied)
	_, err = env.svc.Validate(ctx, readOnly, ValidateInput{Source: receipt().Source})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "validate is a write-scope operation")
	_, err = env.svc.Get(ctx, writeOnly, id, 0)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "reads need template:read")
	_, err = env.svc.List(ctx, writeOnly, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.ListVersions(ctx, writeOnly, id, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Preview(ctx, writeOnly, PreviewInput{TemplateID: id})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.List(ctx, anonymous, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	_, err = env.svc.Get(ctx, env.devB, id, 0)
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.Preview(ctx, env.devB, PreviewInput{TemplateID: id})
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.ListVersions(ctx, env.devB, id, model.PageRequest{})
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.Publish(ctx, env.devB, id, 1, "")
	requireReason(t, err, reason.TemplateNotFound)
	err = env.svc.Delete(ctx, env.devB, id, "")
	requireReason(t, err, reason.TemplateNotFound)
	other, err := env.svc.List(ctx, env.devB, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, other.Items, "org B sees none of org A's templates")
	sameSlug := env.upsert(env.devB, receipt())
	assert.NotEqual(t, saved.Template.ID, sameSlug.Template.ID, "slugs are per organization")
}

func TestGetPicksTheVersion(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	first := env.upsert(env.devA, receipt())
	id := string(first.Template.ID)
	env.clock.Advance(time.Minute)
	next := receipt()
	next.Source.HTML = "<p>v2 {{ name }}</p>"
	env.upsert(env.devA, next)
	ctx := t.Context()

	detail, err := env.svc.Get(ctx, env.devA, id, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, detail.Version.Number, "nothing is published: the newest version")

	_, err = env.svc.Publish(ctx, env.devA, id, 1, "pub-1")
	require.NoError(t, err)
	detail, err = env.svc.Get(ctx, env.devA, id, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, detail.Version.Number, "the published version wins")
	assert.Equal(t, 1, detail.Template.ActiveVersion)

	detail, err = env.svc.Get(ctx, env.devA, id, 2)
	require.NoError(t, err)
	assert.Equal(t, 2, detail.Version.Number, "an explicit version")

	_, err = env.svc.Get(ctx, env.devA, id, 7)
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.Get(ctx, env.devA, id, -1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Get(ctx, env.devA, "tpl_malformed", 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestGetATemplateWithoutVersions(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	empty := model.Template{ID: model.NewTemplateID(model.UUID{1}), OrgID: env.orgA, Slug: "empty", Name: "Empty", Stream: model.StreamTransactional, CreatedAt: epoch}
	require.NoError(t, env.stores.Templates.CreateTemplate(t.Context(), env.orgA, empty))

	detail, err := env.svc.Get(t.Context(), env.devA, string(empty.ID), 0)
	require.NoError(t, err)
	assert.Nil(t, detail.Version)
	_, err = env.svc.Preview(t.Context(), env.devA, PreviewInput{TemplateID: string(empty.ID)})
	requireReason(t, err, reason.TemplateNotFound)
}

func TestListAndListVersionsPage(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	for _, slug := range []string{"one", "two", "three"} {
		in := receipt()
		in.Slug = slug
		env.upsert(env.devA, in)
		env.clock.Advance(time.Second)
	}
	page, err := env.svc.List(t.Context(), env.devA, model.PageRequest{Size: 2})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "three", page.Items[0].Slug, "newest first")
	assert.NotEmpty(t, page.NextCursor)
	rest, err := env.svc.List(t.Context(), env.devA, model.PageRequest{Size: 2, Cursor: page.NextCursor})
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Equal(t, "one", rest.Items[0].Slug)

	_, err = env.svc.List(t.Context(), env.devA, model.PageRequest{Cursor: "garbage"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.ListVersions(t.Context(), env.devA, "bad", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestPublishAndDelete(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	saved := env.upsert(env.devA, receipt())
	id := string(saved.Template.ID)
	ctx := t.Context()

	published, err := env.svc.Publish(ctx, env.devA, id, 1, "")
	require.NoError(t, err)
	assert.Equal(t, saved.Version.ID, published.ActiveVersionID)
	again, err := env.svc.Publish(ctx, env.devA, id, 1, "")
	require.NoError(t, err, "publishing the active version again is harmless")
	assert.Equal(t, published.ActiveVersionID, again.ActiveVersionID)

	_, err = env.svc.Publish(ctx, env.devA, id, 9, "")
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.Publish(ctx, env.devA, id, 0, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Publish(ctx, env.devA, id, 1, "bad key\n")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Publish(ctx, env.devA, "nope", 1, "")
	require.ErrorIs(t, err, model.ErrInvalid)

	require.ErrorIs(t, env.svc.Delete(ctx, env.devA, id, "bad key\n"), model.ErrInvalid)
	require.ErrorIs(t, env.svc.Delete(ctx, env.devA, "nope", ""), model.ErrInvalid)
	require.NoError(t, env.svc.Delete(ctx, env.devA, id, "del-1"))
	requireReason(t, env.svc.Delete(ctx, env.devA, id, ""), reason.TemplateNotFound)
	_, err = env.svc.Get(ctx, env.devA, id, 0)
	requireReason(t, err, reason.TemplateNotFound)
	assert.Contains(t, env.auditActions(env.orgA), ActionDelete)
	assert.Contains(t, env.auditActions(env.orgA), ActionPublish)
}

func TestPreview(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	saved := env.upsert(env.devA, receipt())
	id := string(saved.Template.ID)

	preview, err := env.svc.Preview(t.Context(), env.devA, PreviewInput{
		TemplateID: id, Variables: map[string]any{"name": "<Ana>", "total": "49.00"},
	})

	require.NoError(t, err)
	assert.Equal(t, "Receipt [order_id]", preview.Rendered.Subject, "a missing variable shows its name")
	assert.Equal(t, "<p>Hi &lt;Ana&gt;, total 49.00</p>", preview.Rendered.HTML)
	assert.Equal(t, []string{"order_id"}, preview.MissingVars)
	assert.Equal(t, []string{"name", "order_id", "total"}, preview.RequiredVars)
	require.NotNil(t, preview.Lint)
	assert.Equal(t, policy.VerdictWarn, preview.Lint.Verdict)

	_, err = env.svc.Preview(t.Context(), env.devA, PreviewInput{TemplateID: id, Variables: map[string]any{"a-b": 1}})
	require.ErrorIs(t, err, model.ErrInvalid, "bad variables are the caller's mistake")
	assert.NotErrorIs(t, err, ErrVariables)
}

func TestPreviewReportsATemplateThatCannotRender(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Source.HTML = `<a href="{{ url }}">x</a>`
	saved := env.upsert(env.devA, in)

	_, err := env.svc.Preview(t.Context(), env.devA, PreviewInput{TemplateID: string(saved.Template.ID), Variables: map[string]any{"url": "javascript:x", "order_id": "1"}})

	requireReason(t, err, reason.TemplateInvalid)
}

func TestValidate(t *testing.T) {
	t.Parallel()
	env := newFixture(t)

	validated, err := env.svc.Validate(t.Context(), env.devA, ValidateInput{
		Source: Source{Subject: "Hi {{ name }}", MJML: "<mjml>Hello {{ name }}</mjml>"}, Variables: map[string]any{"name": "Ana"},
	})

	require.NoError(t, err)
	assert.Equal(t, "Hi Ana", validated.Preview.Rendered.Subject)
	assert.Contains(t, validated.Preview.Rendered.HTML, "Hello Ana")
	assert.Empty(t, validated.Preview.MissingVars)
	assert.Equal(t, []string{"name"}, validated.Preview.RequiredVars)
	require.NotNil(t, validated.Preview.Lint)
	page, err := env.svc.List(t.Context(), env.devA, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "validate stores nothing")
	assert.Empty(t, env.auditActions(env.orgA))

	_, err = env.svc.Validate(t.Context(), env.devA, ValidateInput{Source: Source{Subject: "Hi", HTML: "{% if %}"}})
	requireReason(t, err, reason.TemplateInvalid)
	_, err = env.svc.Validate(t.Context(), env.devA, ValidateInput{Source: receipt().Source, Stream: "bulk"})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.Validate(t.Context(), env.devA, ValidateInput{Source: receipt().Source, Stream: model.StreamMarketing})
	require.NoError(t, err)
}

func TestRenderForSend(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Publish = true
	env.upsert(env.devA, in)
	variables := map[string]any{"name": "<Ana>", "total": "49.00", "order_id": "1042"}

	rendered, err := env.svc.RenderForSend(t.Context(), env.orgA, model.StreamTransactional, "receipt", variables)

	require.NoError(t, err)
	assert.Equal(t, "Receipt 1042", rendered.Subject)
	assert.Equal(t, "<p>Hi &lt;Ana&gt;, total 49.00</p>", rendered.HTML)
	assert.Equal(t, "Hi <Ana>, total 49.00\n", rendered.Text)

	upper, err := env.svc.RenderForSend(t.Context(), env.orgA, model.StreamTransactional, "RECEIPT", variables)
	require.NoError(t, err, "slugs are case-insensitive")
	assert.Equal(t, rendered, upper)
}

func TestRenderForSendUsesTheActiveVersion(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Publish = true
	env.upsert(env.devA, in)
	env.clock.Advance(time.Minute)
	draft := receipt()
	draft.Source.HTML = "<p>DRAFT {{ name }}</p>"
	env.upsert(env.devA, draft)

	rendered, err := env.svc.RenderForSend(t.Context(), env.orgA, model.StreamTransactional, "receipt", map[string]any{"name": "A", "total": "1", "order_id": "2"})

	require.NoError(t, err)
	assert.NotContains(t, rendered.HTML, "DRAFT", "an unpublished draft is never sent")
}

func TestRenderForSendRefuses(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	published := receipt()
	published.Publish = true
	env.upsert(env.devA, published)
	draftOnly := receipt()
	draftOnly.Slug = "draft-only"
	env.upsert(env.devA, draftOnly)
	marketing := receipt()
	marketing.Slug = "news"
	marketing.Stream = model.StreamMarketing
	marketing.Publish = true
	env.upsert(env.devA, marketing)
	full := map[string]any{"name": "A", "total": "1", "order_id": "2"}
	ctx := t.Context()

	_, err := env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "unknown", full)
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.RenderForSend(ctx, env.orgB, model.StreamTransactional, "receipt", full)
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "draft-only", full)
	requireReason(t, err, reason.TemplateNotFound)
	_, err = env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "news", full)
	requireReason(t, err, reason.TemplateInvalid)

	_, err = env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "receipt", map[string]any{"name": "A"})
	rejection := requireReason(t, err, reason.TemplateVariableMissing)
	assert.Equal(t, "order_id,total", rejection.Metadata["variables"])
	assert.Contains(t, rejection.Message, "order_id, total")

	_, err = env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "receipt", map[string]any{"name": nil, "total": nil, "order_id": nil})
	require.NoError(t, err, "null is a value")
	_, err = env.svc.RenderForSend(ctx, env.orgA, model.StreamTransactional, "receipt", map[string]any{"name": "A", "total": "1", "order_id": "2", "bad-name": 1})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestUpsertAuditsWithoutContent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	in := receipt()
	in.Source.Subject = "secret subject {{ order_id }}"
	env.upsert(env.devA, in)

	page, err := env.stores.Audit.ListAudit(t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, audit.ResultOK, page.Items[0].ResultReason)
	assert.NotContains(t, page.Items[0].Action, "secret")
}

func TestCheckSendableAnswersLikeRenderForSendWithoutRendering(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	published := receipt()
	published.Publish = true
	env.upsert(env.devA, published)
	draftOnly := receipt()
	draftOnly.Slug = "draft-only"
	env.upsert(env.devA, draftOnly)
	full := map[string]any{"name": "A", "total": "1", "order_id": "2"}
	ctx := t.Context()

	require.NoError(t, env.svc.CheckSendable(ctx, env.orgA, model.StreamTransactional, "receipt", full))
	requireReason(t, env.svc.CheckSendable(ctx, env.orgA, model.StreamTransactional, "draft-only", full), reason.TemplateNotFound)
	requireReason(t, env.svc.CheckSendable(ctx, env.orgB, model.StreamTransactional, "receipt", full), reason.TemplateNotFound)
	requireReason(t, env.svc.CheckSendable(ctx, env.orgA, model.StreamMarketing, "receipt", full), reason.TemplateInvalid)
	requireReason(t, env.svc.CheckSendable(ctx, env.orgA, model.StreamTransactional, "receipt", nil), reason.TemplateVariableMissing)
}
