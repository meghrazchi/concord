package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const oneOffSchedule = `{"domain":"example.com","kind":"one_off","run_at":"2026-12-20T09:00:00Z","from":"hi@example.com",` +
	`"recipients":["ana@example.org"],"subject":"Reminder","text":"See you","idempotency_key":"sched-1"`

func TestInvokeSchedulesCreateNeedsConfirmation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "schedules.create", oneOffSchedule+`}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Empty(t, testEnv.fake.ScheduleCreates(), "nothing is scheduled without confirmation")

	res = testEnv.invoke(t, "schedules.create", oneOffSchedule+`,"confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	sched := asMap(t, res.Content)["schedule"].(map[string]any)
	assert.Equal(t, "active", sched["status"])
	assert.Equal(t, "one_off", sched["kind"])
	assert.Equal(t, "dom_a", sched["domain_id"])
	assert.EqualValues(t, 1, sched["recipient_count"])
	assert.Equal(t, "2026-12-20T09:00:00Z", sched["next_run_at"])
	assert.NotContains(t, sched, "last_run_outcome", "no run yet")

	creates := testEnv.fake.ScheduleCreates()
	require.Len(t, creates, 1)
	assert.Equal(t, corev1.ScheduleKind_SCHEDULE_KIND_ONE_OFF, creates[0].GetKind())
	assert.Equal(t, "dom_a", creates[0].GetDomainId())
	assert.Equal(t, "sched-1", creates[0].GetIdempotencyKey())
	assert.Equal(t, "ana@example.org", creates[0].GetPayload().GetRecipients()[0].GetEmail())
}

func TestInvokeSchedulesCreateKinds(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	const body = `"from":"hi@example.com","recipients":["ana@example.org"],"zones":{"ana@example.org":"Asia/Tokyo"},` +
		`"subject":"Hi","html":"<p>Hi</p>","tags":["promo"],"tracking":false,"idempotency_key":"%s","confirm":true}`
	res := testEnv.invoke(t, "schedules.create",
		`{"domain":"dom_a","kind":"cron","cron_expr":"0 9 * * 1","timezone":"Europe/Berlin",`+`"from":"hi@example.com","recipients":["a@example.org"],"subject":"Hi","text":"x","idempotency_key":"cron-1","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	res = testEnv.invoke(t, "schedules.create",
		`{"domain":"dom_a","kind":"recipient_tz","local_run_at":"2026-12-20T09:00:00",`+body[:len(body)-len(`"idempotency_key":"%s","confirm":true}`)]+`"idempotency_key":"tz-1","confirm":true}`)
	require.False(t, res.IsError, res.Fix)

	creates := testEnv.fake.ScheduleCreates()
	require.Len(t, creates, 2)
	assert.Equal(t, corev1.ScheduleKind_SCHEDULE_KIND_CRON, creates[0].GetKind())
	assert.Equal(t, "0 9 * * 1", creates[0].GetCronExpr())
	assert.Equal(t, "Europe/Berlin", creates[0].GetTimezone())
	assert.Equal(t, corev1.ScheduleKind_SCHEDULE_KIND_RECIPIENT_TZ, creates[1].GetKind())
	assert.Equal(t, "2026-12-20T09:00:00", creates[1].GetLocalRunTime())
	assert.Equal(t, "Asia/Tokyo", creates[1].GetPayload().GetRecipients()[0].GetTimezone())
	require.NotNil(t, creates[1].GetPayload().Tracking)
	assert.False(t, creates[1].GetPayload().GetTracking())
	assert.Equal(t, []string{"promo"}, creates[1].GetPayload().GetTags())
}

func TestInvokeSchedulesCreateTakesATemplate(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	const head = `{"domain":"dom_a","kind":"cron","cron_expr":"0 9 * * 1","from":"hi@example.com","recipients":["a@example.org"],`
	res := testEnv.invoke(t, "schedules.create",
		head+`"template_slug":"receipt","variables":{"order_id":"1042"},"idempotency_key":"tpl-1","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	creates := testEnv.fake.ScheduleCreates()
	require.Len(t, creates, 1)
	assert.Equal(t, "receipt", creates[0].GetPayload().GetTemplateSlug())
	assert.Equal(t, "1042", creates[0].GetPayload().GetVariables().AsMap()["order_id"])

	for name, body := range map[string]string{
		"template and subject":     `"template_slug":"receipt","subject":"x","idempotency_key":"k","confirm":true}`,
		"variables without slug":   `"subject":"x","text":"x","variables":{"a":1},"idempotency_key":"k","confirm":true}`,
		"neither subject nor slug": `"idempotency_key":"k","confirm":true}`,
	} {
		res := testEnv.invoke(t, "schedules.create", head+body)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}
	assert.Len(t, testEnv.fake.ScheduleCreates(), 1)
}

func TestInvokeSchedulesCreateErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	for name, tc := range map[string]struct {
		input string
		want  reason.Reason
	}{
		"no body":        {`{"domain":"dom_a","kind":"cron","from":"a@example.com","recipients":["a@example.org"],"subject":"x","idempotency_key":"k","confirm":true}`, reason.InvalidArgument},
		"bad run_at":     {`{"domain":"dom_a","kind":"one_off","run_at":"tomorrow","from":"a@example.com","recipients":["a@example.org"],"subject":"x","text":"x","idempotency_key":"k","confirm":true}`, reason.InvalidArgument},
		"unknown domain": {`{"domain":"nope.example","kind":"cron","from":"a@example.com","recipients":["a@example.org"],"subject":"x","text":"x","idempotency_key":"k","confirm":true}`, reason.NotFound},
		"unknown field":  {`{"domain":"dom_a","kind":"cron","from":"a@example.com","recipients":["a@example.org"],"subject":"x","text":"x","idempotency_key":"k","confirm":true,"extra":1}`, reason.InvalidArgument},
		"no recipients":  {`{"domain":"dom_a","kind":"cron","from":"a@example.com","recipients":[],"subject":"x","text":"x","idempotency_key":"k","confirm":true}`, reason.InvalidArgument},
		"stray zone":     {`{"domain":"dom_a","kind":"recipient_tz","local_run_at":"2026-12-20T09:00:00","zones":{"x@example.org":"Asia/Tokyo"},"from":"a@example.com","recipients":["a@example.org"],"subject":"x","text":"x","idempotency_key":"k","confirm":true}`, reason.InvalidArgument},
		"bad kind":       {`{"domain":"dom_a","kind":"weekly","from":"a@example.com","recipients":["a@example.org"],"subject":"x","text":"x","idempotency_key":"k","confirm":true}`, reason.InvalidArgument},
	} {
		res := testEnv.invoke(t, "schedules.create", tc.input)
		require.True(t, res.IsError, name)
		assert.Equal(t, tc.want, res.Reason, name)
	}
	assert.Empty(t, testEnv.fake.ScheduleCreates())

	readOnly := newEnv(t, nil, "send:read", "audit:write")
	res := readOnly.invoke(t, "schedules.create", oneOffSchedule+`,"confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
}

func TestInvokeSchedulesListAndCancel(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "schedules.list", `{}`)
	require.False(t, res.IsError, res.Fix)
	assert.Empty(t, asMap(t, res.Content)["schedules"], "an empty list is [] not null")

	for _, key := range []string{"a", "b"} {
		res = testEnv.invoke(t, "schedules.create", `{"domain":"dom_a","kind":"cron","cron_expr":"0 9 * * *","from":"hi@example.com",`+
			`"recipients":["ana@example.org"],"subject":"x","text":"x","idempotency_key":"`+key+`","confirm":true}`)
		require.False(t, res.IsError, res.Fix)
	}
	res = testEnv.invoke(t, "schedules.list", `{"limit":1}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "1", out["next_cursor"])
	first := out["schedules"].([]any)[0].(map[string]any)
	assert.Equal(t, "sch_2", first["id"], "newest first")
	assert.NotContains(t, first, "subject", "message content is not returned")

	res = testEnv.invoke(t, "schedules.list", `{"cursor":"1"}`)
	require.False(t, res.IsError, res.Fix)
	assert.NotContains(t, asMap(t, res.Content), "next_cursor")

	res = testEnv.invoke(t, "schedules.cancel", `{"schedule_id":"sch_2"}`)
	require.False(t, res.IsError, res.Fix)
	assert.Equal(t, "canceled", asMap(t, res.Content)["schedule"].(map[string]any)["status"])

	res = testEnv.invoke(t, "schedules.cancel", `{"schedule_id":"sch_404"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.NotFound, res.Reason)

	res = testEnv.invoke(t, "schedules.list", `{"limit":101}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
}
