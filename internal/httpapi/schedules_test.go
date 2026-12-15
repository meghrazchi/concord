package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const scheduleBody = `{"domain_id":"dom_1","kind":"recipient_tz","local_run_at":"2026-12-20T09:00:00","timezone":"Europe/Berlin",` +
	`"payload":{"from":"news@example.com","subject":"Hi","text":"Hello","tags":["promo"],"tracking":false,` +
	`"recipients":[{"email":"ada@example.org","timezone":"Asia/Tokyo"}]}}`

func TestCreateSchedule(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: scheduleBody})

	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.CreateScheduleRequest)
	assert.Equal(t, "k-1", req.GetIdempotencyKey())
	assert.Equal(t, corev1.ScheduleKind_SCHEDULE_KIND_RECIPIENT_TZ, req.GetKind())
	assert.Equal(t, "2026-12-20T09:00:00", req.GetLocalRunTime())
	assert.Equal(t, "Asia/Tokyo", req.GetPayload().GetRecipients()[0].GetTimezone())
	assert.False(t, req.GetPayload().GetTracking())
	body := decode(t, recorder)
	assert.Equal(t, "sch_1", body["id"])
	assert.Equal(t, "recipient_tz", body["kind"])
	assert.Equal(t, "active", body["status"])
	assert.Equal(t, "partial", body["last_run_outcome"])
	assert.Equal(t, "SUPPRESSED", body["last_run_reason"])
	assert.Nil(t, body["cron_expr"])
	assert.Equal(t, "2026-12-20T09:00:00", body["local_run_at"])
	slots := body["slots"].([]any)
	assert.Equal(t, "Asia/Tokyo", slots[0].(map[string]any)["timezone"])
}

func TestCreateScheduleForwardsOneOffAndVariables(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	body := `{"domain_id":"dom_1","kind":"one_off","run_at":"2026-12-20T09:00:00Z","payload":{"from":"a@example.com",` +
		`"template_slug":"welcome","variables":{"name":"Ada"},"recipients":[{"email":"ada@example.org"}]}}`

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: body})

	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.CreateScheduleRequest)
	assert.Equal(t, int64(1797757200), req.GetRunTime().GetSeconds())
	assert.Equal(t, "Ada", req.GetPayload().GetVariables().AsMap()["name"])
}

func TestCreateScheduleRefusesBadRequests(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	tooMany := `{"domain_id":"dom_1","kind":"one_off","payload":{"recipients":[` + strings.Repeat(`{"email":"a@example.org"},`, 100) + `{"email":"b@example.org"}]}}`
	cases := map[string]struct {
		spec  reqSpec
		field string
	}{
		"no idempotency key": {reqSpec{method: "POST", path: "/v1/schedules", body: scheduleBody}, "Idempotency-Key"},
		"no domain":          {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: `{"kind":"cron","payload":{"recipients":[{"email":"a@example.org"}]}}`}, "domain_id"},
		"unknown kind":       {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: `{"domain_id":"dom_1","kind":"weekly","payload":{"recipients":[{"email":"a@example.org"}]}}`}, "kind"},
		"no recipients":      {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: `{"domain_id":"dom_1","kind":"cron","payload":{"recipients":[]}}`}, "payload.recipients"},
		"too many":           {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: tooMany}, "payload.recipients"},
		"bad run_at":         {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: `{"domain_id":"dom_1","kind":"one_off","run_at":"tomorrow","payload":{"recipients":[{"email":"a@example.org"}]}}`}, ""},
		"unknown field":      {reqSpec{method: "POST", path: "/v1/schedules", headers: idem, body: `{"domain_id":"dom_1","kind":"cron","when":"now","payload":{"recipients":[{"email":"a@example.org"}]}}`}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := core.callCount()
			recorder := do(t, api, tc.spec)
			require.Equal(t, 400, recorder.Code, recorder.Body.String())
			assert.Equal(t, string(reason.InvalidArgument), decode(t, recorder)["reason"])
			assert.Equal(t, before, core.callCount(), "nothing reaches the core")
		})
	}
}

func TestScheduleReadsAndChanges(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/schedules?limit=5&cursor=c1"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	page := core.last().msg.(*corev1.ListSchedulesRequest).GetPage()
	assert.Equal(t, int32(5), page.GetPageSize())
	assert.Equal(t, "c1", page.GetPageToken())
	assert.Len(t, decode(t, recorder)["data"], 1)

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/schedules/sch_1"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "sch_1", core.last().msg.(*corev1.GetScheduleRequest).GetId())

	for path, want := range map[string]string{
		"POST /v1/schedules/sch_1/pause":  "paused",
		"POST /v1/schedules/sch_1/resume": "active",
		"DELETE /v1/schedules/sch_1":      "canceled",
	} {
		method, route, _ := strings.Cut(path, " ")
		recorder = do(t, api, reqSpec{method: method, path: route})
		require.Equal(t, 200, recorder.Code, path+recorder.Body.String())
		assert.Equal(t, want, decode(t, recorder)["status"], path)
	}
}

func TestScheduleEndpointsNeedABearerKey(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, spec := range []reqSpec{
		{method: "GET", path: "/v1/schedules"},
		{method: "GET", path: "/v1/schedules/sch_1"},
		{method: "POST", path: "/v1/schedules/sch_1/pause"},
		{method: "POST", path: "/v1/schedules/sch_1/resume"},
		{method: "DELETE", path: "/v1/schedules/sch_1"},
		{method: "POST", path: "/v1/schedules", headers: idem, body: scheduleBody},
	} {
		spec.noAuth = true
		recorder := do(t, api, spec)
		assert.Equal(t, 401, recorder.Code, spec.method+" "+spec.path)
	}
	assert.Zero(t, core.callCount())
}

func TestScheduleStateConflictsAreProblems(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.ScheduleState, "", nil))

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/schedules/sch_1/resume"})

	require.Equal(t, 409, recorder.Code)
	assert.Equal(t, "SCHEDULE_STATE_CONFLICT", decode(t, recorder)["reason"])
}
