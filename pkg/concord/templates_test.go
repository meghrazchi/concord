package concord

import (
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTemplateClient(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var seen []string
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch {
		case r.URL.Path == "/v1/templates" && r.Method == http.MethodPost:
			writeJSON(w, 201, SavedTemplate{Template: Template{ID: "tpl_1", Slug: "receipt"}, Version: TemplateVersion{Number: 1, RequiredVariables: []string{"id"}}})
		case r.URL.Path == "/v1/templates" && r.Method == http.MethodGet:
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, 200, Page[Template]{Data: []Template{{ID: "tpl_1"}}, NextCursor: "c2"})
				return
			}
			writeJSON(w, 200, Page[Template]{Data: []Template{{ID: "tpl_2"}}})
		case r.URL.Path == "/v1/templates/tpl_1" && r.Method == http.MethodGet:
			writeJSON(w, 200, TemplateDetail{Template: Template{ID: "tpl_1", ActiveVersion: 1}, Version: &TemplateVersion{Number: 1, HTML: "<p>x</p>"}})
		case r.URL.Path == "/v1/templates/tpl_1" && r.Method == http.MethodDelete:
			w.WriteHeader(204)
		case r.URL.Path == "/v1/templates/tpl_1/versions":
			writeJSON(w, 200, Page[TemplateVersion]{Data: []TemplateVersion{{Number: 1}}})
		case r.URL.Path == "/v1/templates/tpl_1/preview", r.URL.Path == "/v1/templates/validate":
			writeJSON(w, 200, TemplatePreview{Subject: "Hi", MissingVariables: []string{"id"}})
		case r.URL.Path == "/v1/templates/tpl_1/versions/2/publish":
			writeJSON(w, 200, map[string]any{"template": Template{ID: "tpl_1", ActiveVersion: 2}})
		default:
			problemJSON(w, 404, "TEMPLATE_NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	saved, err := client.UpsertTemplate(ctx, &UpsertTemplateRequest{Slug: "receipt", Name: "Receipt", Subject: "Hi", HTML: "<p>x</p>", Publish: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"id"}, saved.Version.RequiredVariables)
	_, err = client.UpsertTemplate(ctx, &UpsertTemplateRequest{Slug: "receipt"})
	require.Error(t, err)
	_, err = client.UpsertTemplate(ctx, nil)
	require.Error(t, err)

	var ids []string
	for tpl, err := range client.Templates(ctx, nil) {
		require.NoError(t, err)
		ids = append(ids, tpl.ID)
	}
	assert.Equal(t, []string{"tpl_1", "tpl_2"}, ids)

	detail, err := client.GetTemplate(ctx, "tpl_1", 3)
	require.NoError(t, err)
	assert.Equal(t, "<p>x</p>", detail.Version.HTML)
	_, err = client.GetTemplate(ctx, "", 0)
	require.Error(t, err)
	_, err = client.GetTemplate(ctx, "tpl_missing", 0)
	require.ErrorIs(t, err, ErrTemplateNotFound)

	versions, err := client.ListTemplateVersions(ctx, "tpl_1", nil)
	require.NoError(t, err)
	assert.Len(t, versions.Data, 1)
	_, err = client.ListTemplateVersions(ctx, "", nil)
	require.Error(t, err)

	preview, err := client.PreviewTemplate(ctx, "tpl_1", 0, map[string]any{"name": "Ana"})
	require.NoError(t, err)
	assert.Equal(t, []string{"id"}, preview.MissingVariables)
	_, err = client.PreviewTemplate(ctx, "", 0, nil)
	require.Error(t, err)
	_, err = client.ValidateTemplate(ctx, &ValidateTemplateRequest{Subject: "Hi", HTML: "x"})
	require.NoError(t, err)
	_, err = client.ValidateTemplate(ctx, nil)
	require.Error(t, err)

	published, err := client.PublishTemplateVersion(ctx, "tpl_1", 2)
	require.NoError(t, err)
	assert.Equal(t, 2, published.ActiveVersion)
	_, err = client.PublishTemplateVersion(ctx, "tpl_1", 0)
	require.Error(t, err)
	_, err = client.PublishTemplateVersion(ctx, "", 1)
	require.Error(t, err)

	require.NoError(t, client.DeleteTemplate(ctx, "tpl_1"))
	require.Error(t, client.DeleteTemplate(ctx, ""))

	mu.Lock()
	defer mu.Unlock()
	assert.Contains(t, seen, "GET /v1/templates/tpl_1?version=3 ")
	assert.Contains(t, seen, `POST /v1/templates/tpl_1/preview {"variables":{"name":"Ana"}}`)
}
