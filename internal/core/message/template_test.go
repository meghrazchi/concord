package message_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// fakeRenderer renders one fixed template and records its calls.
type fakeRenderer struct {
	calls   int
	org     model.OrgID
	stream  model.Stream
	slug    string
	vars    map[string]any
	failure error
}

func (f *fakeRenderer) RenderForSend(_ context.Context, org model.OrgID, stream model.Stream, slug string, variables map[string]any) (message.RenderedTemplate, error) {
	f.calls++
	f.org, f.stream, f.slug, f.vars = org, stream, slug, variables
	if f.failure != nil {
		return message.RenderedTemplate{}, f.failure
	}
	return message.RenderedTemplate{Subject: "Order 1042", Text: "Thanks.", HTML: "<p>Thanks.</p>"}, nil
}

func templated() *message.SendRequest {
	req := request()
	req.Subject, req.Text = "", ""
	req.TemplateSlug, req.Variables = "receipt", map[string]any{"order_id": "1042"}
	return req
}

func TestTemplatedSendRendersThroughTheNormalPath(t *testing.T) {
	t.Parallel()
	renderer := &fakeRenderer{}
	fixture := newFixture(t, withDeps(func(d *message.Deps) { d.Templates = renderer }))

	res, err := fixture.svc.SendMessage(ctxA(t), templated())

	require.NoError(t, err)
	assert.Equal(t, orgA, renderer.org)
	assert.Equal(t, model.StreamTransactional, renderer.stream)
	assert.Equal(t, "receipt", renderer.slug)
	assert.Equal(t, map[string]any{"order_id": "1042"}, renderer.vars)
	content := fixture.blob(t, res.MessageID)
	assert.Contains(t, content, "Subject: Order 1042")
	assert.Contains(t, content, "<p>Thanks.</p>")

	again, err := fixture.svc.SendMessage(ctxA(t), templated())
	require.NoError(t, err)
	assert.Equal(t, res, again, "a replay returns the same message")

	other := templated()
	other.Variables = map[string]any{"order_id": "2000"}
	_, err = fixture.svc.SendMessage(ctxA(t), other)
	requireReason(t, err, reason.IdempotencyConflict)
}

func TestTemplatedSendRefuses(t *testing.T) {
	t.Parallel()
	t.Run("a body next to the template", func(t *testing.T) {
		t.Parallel()
		renderer := &fakeRenderer{}
		fixture := newFixture(t, withDeps(func(d *message.Deps) { d.Templates = renderer }))
		req := templated()
		req.Subject = "Own subject"
		_, err := fixture.svc.SendMessage(ctxA(t), req)
		requireReason(t, err, reason.InvalidArgument)
		assert.Zero(t, renderer.calls)
	})
	t.Run("a platform without templates", func(t *testing.T) {
		t.Parallel()
		fixture := newFixture(t)
		_, err := fixture.svc.SendMessage(ctxA(t), templated())
		requireReason(t, err, reason.Unavailable)
	})
	t.Run("a renderer failure", func(t *testing.T) {
		t.Parallel()
		renderer := &fakeRenderer{failure: model.Reject(reason.TemplateNotFound, "no such template")}
		fixture := newFixture(t, withDeps(func(d *message.Deps) { d.Templates = renderer }))
		_, err := fixture.svc.SendMessage(ctxA(t), templated())
		requireReason(t, err, reason.TemplateNotFound)
		assert.Empty(t, fixture.outbox(t))
	})
}

func TestDraftMIMEBuildsAMessageFromContent(t *testing.T) {
	t.Parallel()
	raw, err := message.DraftMIME(model.StreamTransactional, "Hi", "", "<p>Hello</p>", "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A", epoch)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "Subject: Hi")
	assert.Contains(t, string(raw), "Hello")

	_, err = message.DraftMIME(model.StreamTransactional, "bad\r\nsubject", "x", "", "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A", epoch)
	require.Error(t, err)
}
