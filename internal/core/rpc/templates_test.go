package rpc_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestTemplateRoundTrip(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	key := stack.adminA

	saved, err := stack.templates.UpsertTemplate(ctx, identAuthed(key, &corev1.UpsertTemplateRequest{
		Slug: "receipt", Name: "Receipt", Subject: "Order {{ order_id }}", Html: "<p>Hi {{ name }}</p>", IdempotencyKey: "tpl-1",
	}))
	require.NoError(t, err)
	id := saved.Msg.GetTemplate().GetId()
	assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, saved.Msg.GetTemplate().GetStream())
	assert.EqualValues(t, 1, saved.Msg.GetVersion().GetNumber())
	assert.Equal(t, []string{"name", "order_id"}, saved.Msg.GetVersion().GetRequiredVariables())
	assert.Zero(t, saved.Msg.GetTemplate().GetActiveVersion())

	published, err := stack.templates.PublishVersion(ctx, identAuthed(key, &corev1.PublishVersionRequest{TemplateId: id, Version: 1, IdempotencyKey: "pub-1"}))
	require.NoError(t, err)
	assert.EqualValues(t, 1, published.Msg.GetTemplate().GetActiveVersion())

	got, err := stack.templates.GetTemplate(ctx, identAuthed(key, &corev1.GetTemplateRequest{TemplateId: id}))
	require.NoError(t, err)
	assert.Equal(t, "<p>Hi {{ name }}</p>", got.Msg.GetVersion().GetHtml())

	listed, err := stack.templates.ListTemplates(ctx, identAuthed(key, &corev1.ListTemplatesRequest{}))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetTemplates(), 1)
	versions, err := stack.templates.ListTemplateVersions(ctx, identAuthed(key, &corev1.ListTemplateVersionsRequest{TemplateId: id}))
	require.NoError(t, err)
	require.Len(t, versions.Msg.GetVersions(), 1)
	assert.Empty(t, versions.Msg.GetVersions()[0].GetHtml(), "version lists carry no bodies")

	variables, err := structpb.NewStruct(map[string]any{"name": "Ana"})
	require.NoError(t, err)
	preview, err := stack.templates.PreviewTemplate(ctx, identAuthed(key, &corev1.PreviewTemplateRequest{TemplateId: id, Variables: variables}))
	require.NoError(t, err)
	assert.Equal(t, "<p>Hi Ana</p>", preview.Msg.GetPreview().GetHtml())
	assert.Equal(t, "Order [order_id]", preview.Msg.GetPreview().GetSubject())
	assert.Equal(t, []string{"order_id"}, preview.Msg.GetPreview().GetMissingVariables())
	assert.Nil(t, preview.Msg.GetPreview().GetLint(), "the stack has no content linter")

	validated, err := stack.templates.ValidateTemplate(ctx, identAuthed(key, &corev1.ValidateTemplateRequest{Subject: "Hi", Html: "<p>x</p>"}))
	require.NoError(t, err)
	assert.Equal(t, "<p>x</p>", validated.Msg.GetPreview().GetHtml())

	_, err = stack.templates.DeleteTemplate(ctx, identAuthed(key, &corev1.DeleteTemplateRequest{TemplateId: id, IdempotencyKey: "del-1"}))
	require.NoError(t, err)
	_, err = stack.templates.GetTemplate(ctx, identAuthed(key, &corev1.GetTemplateRequest{TemplateId: id}))
	requireReason(t, err, reason.TemplateNotFound)
}

func TestTemplateErrorsCarryTheirReasons(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()

	_, err := stack.templates.UpsertTemplate(ctx, identAuthed(stack.adminA, &corev1.UpsertTemplateRequest{
		Slug: "broken", Name: "Broken", Subject: "Hi", Html: "{% if %}", IdempotencyKey: "tpl-bad",
	}))
	requireReason(t, err, reason.TemplateInvalid)
	_, err = stack.templates.UpsertTemplate(ctx, identAuthed(stack.adminA, &corev1.UpsertTemplateRequest{
		Slug: "odd", Name: "Odd", Subject: "Hi", Html: "<p>x</p>", Stream: corev1.Stream(9),
	}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.templates.ValidateTemplate(ctx, identAuthed(stack.adminA, &corev1.ValidateTemplateRequest{Subject: "Hi", Html: "<p>x</p>", Stream: corev1.Stream(9)}))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = stack.templates.GetTemplate(ctx, identAuthed(stack.adminA, &corev1.GetTemplateRequest{TemplateId: "tpl_missing"}))
	require.Error(t, err)
}

func TestTemplateScopes(t *testing.T) {
	t.Parallel()
	stack := newIdentStack(t)
	ctx := t.Context()
	readOnly, _ := stack.createKey(stack.adminA, "template:read")
	writeOnly, _ := stack.createKey(stack.adminA, "template:write")
	noScope, _ := stack.createKey(stack.adminA, "send:tx")

	_, err := stack.templates.UpsertTemplate(ctx, identAuthed(readOnly, &corev1.UpsertTemplateRequest{Slug: "x", Name: "X", Subject: "Hi", Html: "<p>x</p>"}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "reading is not writing")
	_, err = stack.templates.ListTemplates(ctx, identAuthed(writeOnly, &corev1.ListTemplatesRequest{}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "writing is not reading")
	_, err = stack.templates.ListTemplates(ctx, identAuthed(readOnly, &corev1.ListTemplatesRequest{}))
	require.NoError(t, err)
	_, err = stack.templates.ListTemplates(ctx, identAuthed(noScope, &corev1.ListTemplatesRequest{}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = stack.templates.ListTemplates(ctx, identAuthed("", &corev1.ListTemplatesRequest{}))
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
}

func TestTemplatedSend(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	ctx := t.Context()
	org, other := stack.orgs[0], stack.orgs[1]
	send := func(key, slug string, variables map[string]any) error {
		fields, err := structpb.NewStruct(variables)
		require.NoError(t, err)
		_, err = stack.realMessages.SendMessage(ctx, identAuthed(key, &corev1.SendMessageRequest{
			From: "billing@" + org.domainName, To: []string{"ana@example.org"}, TemplateSlug: slug, Variables: fields,
			IdempotencyKey: "send-" + slug + "-" + key[:6],
		}))
		return err
	}

	require.NoError(t, send(org.key, org.templateSlug, nil), "a template without variables sends")
	requireReason(t, send(org.key, other.templateSlug, nil), reason.TemplateNotFound)
	requireReason(t, send(org.key, "nope", nil), reason.TemplateNotFound)

	_, err := stack.templates.UpsertTemplate(ctx, identAuthed(org.key, &corev1.UpsertTemplateRequest{
		Slug: "needs-name", Name: "Needs name", Subject: "Hi {{ name }}", Html: "<p>{{ name }}</p>", Publish: true, IdempotencyKey: "needs-name",
	}))
	require.NoError(t, err)
	requireReason(t, send(org.key, "needs-name", nil), reason.TemplateVariableMissing)
	require.NoError(t, send(org.key, "needs-name", map[string]any{"name": "Ana"}))
}
