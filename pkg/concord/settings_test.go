package concord

import (
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingsClient(t *testing.T) {
	t.Parallel()
	var bodies []string
	var categories []string
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(payload))
		switch {
		case r.URL.Path == "/v1/settings" && r.Method == http.MethodGet:
			categories = append(categories, r.URL.Query().Get("category"))
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, 200, Page[Setting]{Data: []Setting{{Key: "mailboxes.max_count"}}, NextCursor: "c2"})
				return
			}
			writeJSON(w, 200, Page[Setting]{Data: []Setting{{Key: "sending.daily_quota"}}})
		case r.URL.Path == "/v1/settings/sending.daily_quota" && r.Method == http.MethodGet:
			writeJSON(w, 200, Setting{Key: "sending.daily_quota", Value: 500, Source: "organization", Editable: true})
		case r.URL.Path == "/v1/settings/sending.daily_quota" && r.Method == http.MethodPatch:
			if string(payload) == `{"value":99999}` {
				problemJSON(w, 422, "SETTING_OUT_OF_RANGE", "must be between 1 and 1000")
				return
			}
			writeJSON(w, 200, Setting{Key: "sending.daily_quota", Value: 250, Source: "organization"})
		case r.URL.Path == "/v1/settings/sending.mcp_hourly_budget" && r.Method == http.MethodPatch:
			problemJSON(w, 403, "SETTING_NOT_EDITABLE", "staff override in force")
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	var keys []string
	for setting, err := range client.Settings(ctx, "sending", &ListOptions{Limit: 1}) {
		require.NoError(t, err)
		keys = append(keys, setting.Key)
	}
	assert.Equal(t, []string{"mailboxes.max_count", "sending.daily_quota"}, keys)
	assert.Equal(t, []string{"sending", "sending"}, categories)
	page, err := client.ListSettings(ctx, "", nil)
	require.NoError(t, err)
	assert.Len(t, page.Data, 1)

	got, err := client.GetSetting(ctx, "sending.daily_quota")
	require.NoError(t, err)
	assert.Equal(t, "organization", got.Source)
	_, err = client.GetSetting(ctx, "")
	require.Error(t, err)

	updated, err := client.UpdateSetting(ctx, "sending.daily_quota", 250)
	require.NoError(t, err)
	assert.InDelta(t, 250, updated.Value, 0)
	assert.Contains(t, bodies[len(bodies)-1], `{"value":250}`)
	_, err = client.UpdateSetting(ctx, "sending.daily_quota", 99999)
	require.ErrorIs(t, err, ErrSettingOutOfRange)
	_, err = client.UpdateSetting(ctx, "sending.mcp_hourly_budget", 5)
	require.ErrorIs(t, err, ErrSettingNotEditable)
	_, err = client.UpdateSetting(ctx, "sending.daily_quota", nil)
	require.Error(t, err)

	_, err = client.ResetSetting(ctx, "sending.daily_quota")
	require.NoError(t, err)
	assert.Contains(t, bodies[len(bodies)-1], `PATCH /v1/settings/sending.daily_quota {"value":null}`)
}
