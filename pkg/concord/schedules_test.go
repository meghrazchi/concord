package concord

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduleClient(t *testing.T) {
	t.Parallel()
	due := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	var bodies []string
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.Method+" "+r.URL.Path+" "+string(b))
		switch {
		case r.URL.Path == "/v1/schedules" && r.Method == http.MethodPost:
			writeJSON(w, 201, Schedule{ID: "sch_1", Kind: ScheduleOneOff, Status: "active", NextRunAt: &due})
		case r.URL.Path == "/v1/schedules" && r.Method == http.MethodGet:
			if r.URL.Query().Get("cursor") == "" {
				writeJSON(w, 200, Page[Schedule]{Data: []Schedule{{ID: "sch_1"}}, NextCursor: "c2"})
				return
			}
			writeJSON(w, 200, Page[Schedule]{Data: []Schedule{{ID: "sch_2"}}})
		case r.URL.Path == "/v1/schedules/sch_1" && r.Method == http.MethodGet:
			writeJSON(w, 200, Schedule{ID: "sch_1", Slots: []ScheduleSlot{{Timezone: "Asia/Tokyo", DueAt: &due}}})
		case r.URL.Path == "/v1/schedules/sch_1/pause":
			writeJSON(w, 200, Schedule{ID: "sch_1", Status: "paused"})
		case r.URL.Path == "/v1/schedules/sch_1/resume":
			problemJSON(w, 409, "SCHEDULE_STATE_CONFLICT", "its time has passed")
		case r.URL.Path == "/v1/schedules/sch_1" && r.Method == http.MethodDelete:
			writeJSON(w, 200, Schedule{ID: "sch_1", Status: "canceled"})
		default:
			problemJSON(w, 404, "NOT_FOUND", "nope")
		}
	})
	client, _ := newClient(t, mux)
	ctx := t.Context()

	created, err := client.CreateSchedule(ctx, &CreateScheduleRequest{
		DomainID: "dom_1", Kind: ScheduleOneOff, RunAt: &due,
		Payload: SchedulePayload{From: "a@example.com", Subject: "Hi", Text: "Hello", Recipients: []ScheduleRecipient{{Email: "b@example.org"}}},
	}, IdempotencyKey("k-1"))
	require.NoError(t, err)
	assert.Equal(t, "sch_1", created.ID)
	assert.Contains(t, bodies[0], `"run_at":"2026-12-20T08:00:00Z"`)
	_, err = client.CreateSchedule(ctx, &CreateScheduleRequest{DomainID: "dom_1", Kind: ScheduleCron})
	require.Error(t, err)
	_, err = client.CreateSchedule(ctx, nil)
	require.Error(t, err)

	var ids []string
	for s, err := range client.Schedules(ctx, &ListOptions{Limit: 1}) {
		require.NoError(t, err)
		ids = append(ids, s.ID)
	}
	assert.Equal(t, []string{"sch_1", "sch_2"}, ids)

	got, err := client.GetSchedule(ctx, "sch_1")
	require.NoError(t, err)
	assert.Equal(t, "Asia/Tokyo", got.Slots[0].Timezone)
	paused, err := client.PauseSchedule(ctx, "sch_1")
	require.NoError(t, err)
	assert.Equal(t, "paused", paused.Status)
	_, err = client.ResumeSchedule(ctx, "sch_1")
	require.ErrorIs(t, err, ErrScheduleState)
	canceled, err := client.CancelSchedule(ctx, "sch_1")
	require.NoError(t, err)
	assert.Equal(t, "canceled", canceled.Status)
	for _, call := range []func() error{
		func() error { _, err := client.GetSchedule(ctx, ""); return err },
		func() error { _, err := client.PauseSchedule(ctx, ""); return err },
		func() error { _, err := client.CancelSchedule(ctx, ""); return err },
	} {
		require.Error(t, call())
	}
}
