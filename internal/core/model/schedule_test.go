package model_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestScheduleID_roundTripsAndRejectsOtherPrefixes(t *testing.T) {
	t.Parallel()
	id := model.NewScheduleID(model.UUID{1, 2, 3})

	parsed, err := model.ParseScheduleID(string(id))
	require.NoError(t, err)
	uuid, err := id.UUID()
	require.NoError(t, err)

	assert.Equal(t, id, parsed)
	assert.Equal(t, model.UUID{1, 2, 3}, uuid)
	assert.True(t, strings.HasPrefix(string(id), "sch_"))
	_, err = model.ParseScheduleID(string(model.NewDomainID(model.UUID{1})))
	require.ErrorIs(t, err, model.ErrInvalid, "a domain ID is not a schedule ID")
	_, err = model.ParseScheduleID("sch_nope")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestScheduleEnums(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.ScheduleKind{model.ScheduleOneOff, model.ScheduleCron, model.ScheduleRecipientTZ} {
		assert.True(t, kind.Valid(), kind)
	}
	assert.False(t, model.ScheduleKind("weekly").Valid())
	for _, status := range []model.ScheduleStatus{model.ScheduleActive, model.ScheduleRunning, model.SchedulePaused, model.ScheduleCompleted, model.ScheduleCanceled} {
		assert.True(t, status.Valid(), status)
	}
	assert.False(t, model.ScheduleStatus("deleted").Valid())
	assert.True(t, model.ScheduleCompleted.Finished())
	assert.True(t, model.ScheduleCanceled.Finished())
	assert.False(t, model.SchedulePaused.Finished(), "a paused schedule can resume")
	for _, outcome := range []model.ScheduleRunOutcome{model.RunSent, model.RunPartial, model.RunFailed, model.RunAbandoned} {
		assert.True(t, outcome.Valid(), outcome)
	}
	assert.False(t, model.ScheduleRunOutcome("lost").Valid())
}

func payloadOf(recipients ...string) model.SchedulePayload {
	out := model.SchedulePayload{From: "hello@example.com", Subject: "Hi", Text: "Body"}
	for _, email := range recipients {
		out.Recipients = append(out.Recipients, model.ScheduleRecipient{Email: email})
	}
	return out
}

func TestCheckSchedulePayload(t *testing.T) {
	t.Parallel()
	tooMany := make([]string, model.MaxScheduleRecipients+1)
	for i := range tooMany {
		tooMany[i] = "user" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "@example.com"
	}
	cases := []struct {
		name    string
		payload model.SchedulePayload
		field   string // empty: valid
	}{
		{"one recipient", payloadOf("ana@example.com"), ""},
		{"the most recipients", payloadOf(tooMany[:model.MaxScheduleRecipients]...), ""},
		{"no recipients", payloadOf(), "payload.recipients"},
		{"one recipient too many", payloadOf(tooMany...), "payload.recipients"},
		{"an address that is not an address", payloadOf("ana"), "payload.recipients[0].email"},
		{"a display name in the address", payloadOf("Ana <ana@example.com>"), "payload.recipients[0].email"},
		{"the same address twice, spelled differently", payloadOf("ana@example.com", "ANA@Example.com"), "payload.recipients[1].email"},
		{"a template and a subject", model.SchedulePayload{Recipients: payloadOf("ana@example.com").Recipients, TemplateSlug: "welcome", Subject: "x"}, "payload.template_slug"},
		{"variables without a template", model.SchedulePayload{Recipients: payloadOf("ana@example.com").Recipients, Variables: map[string]any{"a": 1}}, "payload.variables"},
		{"a template with variables", model.SchedulePayload{Recipients: payloadOf("ana@example.com").Recipients, TemplateSlug: "welcome", Variables: map[string]any{"name": "Ana"}}, ""},
		{"variables that are too large", model.SchedulePayload{Recipients: payloadOf("ana@example.com").Recipients, TemplateSlug: "welcome", Variables: map[string]any{"big": strings.Repeat("x", model.MaxScheduleVariablesBytes)}}, "payload.variables"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := tc.payload

			err := model.CheckSchedulePayload(&payload)

			if tc.field == "" {
				require.NoError(t, err)
				return
			}
			var invalid *model.ValidationError
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, tc.field, invalid.Field)
		})
	}
}

func TestCheckSchedulePayload_normalizesAddresses(t *testing.T) {
	t.Parallel()
	payload := payloadOf("  Ana@Example.COM ")

	require.NoError(t, model.CheckSchedulePayload(&payload))

	assert.Equal(t, "Ana@example.com", payload.Recipients[0].Email, "the domain is folded, the local part is kept")
}

func validSchedule(kind model.ScheduleKind) (model.Schedule, []model.ScheduleSlot) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	schedule := model.Schedule{
		ID: model.NewScheduleID(model.UUID{1}), OrgID: "org_a", DomainID: "dom_a", Kind: kind, Timezone: "UTC",
		NextRunAt: now, Status: model.ScheduleActive, CreatedAt: now, UpdatedAt: now,
	}
	var slots []model.ScheduleSlot
	switch kind {
	case model.ScheduleCron:
		schedule.CronExpr = "0 9 * * *"
	case model.ScheduleRecipientTZ:
		schedule.LocalRunAt = now
		slots = []model.ScheduleSlot{{Timezone: "UTC", DueAt: now}}
	case model.ScheduleOneOff:
	}
	return schedule, slots
}

func TestCheckSchedule(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.ScheduleKind{model.ScheduleOneOff, model.ScheduleCron, model.ScheduleRecipientTZ} {
		schedule, slots := validSchedule(kind)

		require.NoError(t, model.CheckSchedule("org_a", &schedule, slots), kind)
	}
	cases := map[string]func(*model.Schedule, *[]model.ScheduleSlot){
		"another tenant":     func(s *model.Schedule, _ *[]model.ScheduleSlot) { s.OrgID = "org_b" },
		"no domain":          func(s *model.Schedule, _ *[]model.ScheduleSlot) { s.DomainID = "" },
		"no timezone":        func(s *model.Schedule, _ *[]model.ScheduleSlot) { s.Timezone = "" },
		"a started schedule": func(s *model.Schedule, _ *[]model.ScheduleSlot) { s.LeaseEpoch = 1 },
		"a paused schedule":  func(s *model.Schedule, _ *[]model.ScheduleSlot) { s.Status = model.SchedulePaused },
		"a slot without a zone": func(_ *model.Schedule, slots *[]model.ScheduleSlot) {
			*slots = []model.ScheduleSlot{{DueAt: time.Unix(1, 0)}}
		},
		"a slot that is done":   func(_ *model.Schedule, slots *[]model.ScheduleSlot) { (*slots)[0].CompletedAt = time.Unix(1, 0) },
		"two slots of one zone": func(_ *model.Schedule, slots *[]model.ScheduleSlot) { *slots = append(*slots, (*slots)[0]) },
	}
	for name, mutate := range cases {
		schedule, slots := validSchedule(model.ScheduleRecipientTZ)
		mutate(&schedule, &slots)

		require.ErrorIs(t, model.CheckSchedule("org_a", &schedule, slots), model.ErrInvalid, name)
	}
}

func TestCheckSchedule_refusesSlotsOnAOneOff(t *testing.T) {
	t.Parallel()
	schedule, _ := validSchedule(model.ScheduleOneOff)

	err := model.CheckSchedule("org_a", &schedule, []model.ScheduleSlot{{Timezone: "UTC", DueAt: time.Unix(1, 0)}})

	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestCheckScheduleRunCompletion(t *testing.T) {
	t.Parallel()
	valid := model.ScheduleRunCompletion{Epoch: 1, At: time.Unix(1, 0), Outcome: model.RunSent, Status: model.ScheduleActive, NextRunAt: time.Unix(2, 0)}

	require.NoError(t, model.CheckScheduleRunCompletion(valid))
	for name, mutate := range map[string]func(*model.ScheduleRunCompletion){
		"epoch zero":     func(c *model.ScheduleRunCompletion) { c.Epoch = 0 },
		"no time":        func(c *model.ScheduleRunCompletion) { c.At = time.Time{} },
		"no next run":    func(c *model.ScheduleRunCompletion) { c.NextRunAt = time.Time{} },
		"unknown result": func(c *model.ScheduleRunCompletion) { c.Outcome = "x" },
		"running status": func(c *model.ScheduleRunCompletion) { c.Status = model.ScheduleRunning },
		"long reason":    func(c *model.ScheduleRunCompletion) { c.Reason = strings.Repeat("R", 65) },
	} {
		bad := valid
		mutate(&bad)

		require.ErrorIs(t, model.CheckScheduleRunCompletion(bad), model.ErrInvalid, name)
	}
}

func TestScheduleSlot_pendingUntilCompleted(t *testing.T) {
	t.Parallel()

	assert.True(t, model.ScheduleSlot{}.Pending())
	assert.False(t, model.ScheduleSlot{CompletedAt: time.Unix(1, 0)}.Pending())
}
