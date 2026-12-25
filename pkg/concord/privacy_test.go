package concord

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditAndPrivacyCalls(t *testing.T) {
	t.Parallel()
	const export = `{"id":"pex_1","subject":"organization","status":"pending","size_bytes":0,"failure_code":null}`
	var requests []string
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		body := export
		switch r.URL.Path {
		case "/v1/audit":
			body = `{"data":[{"id":"aud_1","action":"domain.create"}],"next_cursor":null}`
		case "/v1/privacy/exports":
			if r.Method == http.MethodGet {
				body = `{"data":[` + export + `],"next_cursor":null}`
			}
		case "/v1/privacy/exports/pex_1/download":
			w.Header().Set("Content-Type", "application/zip")
			body = "zip"
		}
		_, _ = io.WriteString(w, body)
	}))
	ctx := t.Context()

	events, err := client.ListAuditEvents(ctx, &AuditListOptions{Action: "domain.", From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	assert.Equal(t, "domain.create", events.Data[0].Action)
	_, err = client.ListAuditEvents(ctx, nil)
	require.NoError(t, err)

	created, err := client.CreatePrivacyExport(ctx, ExportOrganization)
	require.NoError(t, err)
	assert.Equal(t, ExportPending, created.Status)
	_, err = client.GetPrivacyExport(ctx, "pex_1")
	require.NoError(t, err)
	exports, err := client.ListPrivacyExports(ctx, nil)
	require.NoError(t, err)
	assert.Len(t, exports.Data, 1)
	content, err := client.DownloadPrivacyExport(ctx, "pex_1")
	require.NoError(t, err)
	assert.Equal(t, "zip", string(content))
	assert.Equal(t, "GET /v1/audit?action=domain.&from=2026-12-01T00%3A00%3A00Z", requests[0])

	for _, call := range []func() error{
		func() error { _, err := client.CreatePrivacyExport(ctx, ""); return err },
		func() error { _, err := client.GetPrivacyExport(ctx, ""); return err },
		func() error { _, err := client.DownloadPrivacyExport(ctx, ""); return err },
	} {
		require.Error(t, call())
	}
}
