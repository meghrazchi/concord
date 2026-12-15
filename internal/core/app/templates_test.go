package app_test

import (
	"io"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TestWireSendsATemplate stores and publishes a template through the mounted
// TemplateService and sends it with template_slug through the same policy
// path as any message.
func TestWireSendsATemplate(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	templates := corev1connect.NewTemplateServiceClient(srv.Client(), srv.URL)
	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)

	_, err := templates.UpsertTemplate(t.Context(), bearer(&corev1.UpsertTemplateRequest{
		Slug: "welcome", Name: "Welcome", Subject: "Hi {{ name }}", Html: "<p>Welcome {{ name }}</p>", Publish: true, IdempotencyKey: "tpl-welcome",
	}))
	require.NoError(t, err)

	_, err = msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"user@example.org"}, TemplateSlug: "welcome", IdempotencyKey: "tpl-send-1",
	}))
	require.Error(t, err)
	got, _, _ := reason.FromError(err)
	assert.Equal(t, reason.TemplateVariableMissing, got)

	variables, err := structpb.NewStruct(map[string]any{"name": "Ana"})
	require.NoError(t, err)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"user@example.org"}, TemplateSlug: "welcome", Variables: variables, IdempotencyKey: "tpl-send-2",
	}))
	require.NoError(t, err)
	assert.NotEmpty(t, sent.Msg.GetMessageId())

	_, err = templates.UpsertTemplate(t.Context(), bearer(&corev1.UpsertTemplateRequest{
		Slug: "mjml", Name: "MJML", Subject: "Hi", Mjml: "<mjml></mjml>", IdempotencyKey: "tpl-mjml",
	}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "without the MJML engine only HTML templates work")
}
