package concord

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCampaignClient(t *testing.T) {
	t.Parallel()
	sendAt := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	var bodies []string
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(b))
		switch {
		case r.URL.Path == "/v1/campaigns" && r.Method == http.MethodPost:
			writeJSON(w, 201, Campaign{ID: "cmp_1", Status: "draft"})
		case r.URL.Path == "/v1/campaigns" && r.Method == http.MethodGet:
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, 200, Page[Campaign]{Data: []Campaign{{ID: "cmp_1"}}, NextCursor: "c2"})
				return
			}
			writeJSON(w, 200, Page[Campaign]{Data: []Campaign{{ID: "cmp_2"}}})
		case r.URL.Path == "/v1/campaigns/cmp_1" && r.Method == http.MethodGet:
			writeJSON(w, 200, Campaign{ID: "cmp_1", Counts: CampaignCounts{Total: 3, Sent: 2, Suppressed: 1}})
		case r.URL.Path == "/v1/campaigns/cmp_1" && r.Method == http.MethodPatch:
			writeJSON(w, 200, Campaign{ID: "cmp_1", Name: "Renamed"})
		case r.URL.Path == "/v1/campaigns/cmp_1/schedule":
			writeJSON(w, 200, Campaign{ID: "cmp_1", Status: "scheduled"})
		case r.URL.Path == "/v1/campaigns/cmp_1/pause":
			writeJSON(w, 200, Campaign{ID: "cmp_1", Status: "paused"})
		case r.URL.Path == "/v1/campaigns/cmp_1/resume":
			problemJSON(w, 409, "CAMPAIGN_STATE_CONFLICT", "already finished")
		case r.URL.Path == "/v1/campaigns/cmp_1/cancel":
			writeJSON(w, 200, Campaign{ID: "cmp_1", Status: "canceled"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	created, err := client.CreateCampaign(ctx, &CreateCampaignRequest{
		Name: "Offer", DomainID: "dom_1", AudienceID: "aud_1", TemplateSlug: "promo", From: "news@example.com",
	}, IdempotencyKey("k-1"))
	require.NoError(t, err)
	assert.Equal(t, "draft", created.Status)
	assert.Contains(t, bodies[0], `"audience_id":"aud_1"`)
	_, err = client.CreateCampaign(ctx, &CreateCampaignRequest{Name: "Offer"})
	require.Error(t, err)
	_, err = client.CreateCampaign(ctx, nil)
	require.Error(t, err)

	var ids []string
	for c, err := range client.Campaigns(ctx, &ListOptions{Limit: 1}) {
		require.NoError(t, err)
		ids = append(ids, c.ID)
	}
	assert.Equal(t, []string{"cmp_1", "cmp_2"}, ids)

	got, err := client.GetCampaign(ctx, "cmp_1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), got.Counts.Sent)
	_, err = client.GetCampaign(ctx, "")
	require.Error(t, err)

	updated, err := client.UpdateCampaign(ctx, "cmp_1", &UpdateCampaignRequest{Name: "Renamed"})
	require.NoError(t, err)
	assert.Equal(t, "Renamed", updated.Name)
	_, err = client.UpdateCampaign(ctx, "cmp_1", nil)
	require.Error(t, err)

	scheduled, err := client.ScheduleCampaign(ctx, "cmp_1", &sendAt)
	require.NoError(t, err)
	assert.Equal(t, "scheduled", scheduled.Status)
	assert.Contains(t, bodies[len(bodies)-1], `"send_at":"2026-12-20T08:00:00Z"`)
	_, err = client.ScheduleCampaign(ctx, "cmp_1", nil)
	require.NoError(t, err)

	paused, err := client.PauseCampaign(ctx, "cmp_1")
	require.NoError(t, err)
	assert.Equal(t, "paused", paused.Status)
	_, err = client.ResumeCampaign(ctx, "cmp_1")
	require.ErrorIs(t, err, ErrCampaignState)
	canceled, err := client.CancelCampaign(ctx, "cmp_1")
	require.NoError(t, err)
	assert.Equal(t, "canceled", canceled.Status)
}
