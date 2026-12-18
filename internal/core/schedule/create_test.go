package schedule_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestCreateOneOff(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	runAt := start.Add(2 * time.Hour)

	created := env.createOneOff(runAt, "ada@example.org")

	assert.Equal(t, model.ScheduleActive, created.Status)
	assert.Equal(t, runAt, created.NextRunAt)
	assert.Equal(t, "UTC", created.Timezone)
	got, err := env.svc.Get(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, created.ID, got.ID)
}

func TestCreateRefusesInvalidInput(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	noBody := payloadTo("ada@example.org")
	noBody.Text = ""
	otherDomain := payloadTo("ada@example.org")
	otherDomain.From = "evil@globex.com"
	withZone := payloadTo("ada@example.org")
	withZone.Recipients[0].Timezone = "Europe/Berlin"
	templated := payloadTo("ada@example.org")
	templated.TemplateSlug = "welcome"
	badZone := payloadTo("ada@example.org")
	badZone.From = "nonsense"
	soon := start.Add(time.Hour)

	cases := []struct {
		name  string
		input schedule.CreateInput
		want  error // nil: a *model.RejectionError
	}{
		{"run_at in the past", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: start.Add(-time.Hour), Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"run_at too far ahead", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: start.Add(schedule.MaxHorizon + time.Hour), Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"one_off without run_at", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"one_off with cron_expr", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, CronExpr: "* * * * *", Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"unknown kind", schedule.CreateInput{DomainID: string(domainA), Kind: "weekly", RunAt: soon, Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"bad cron expression", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "every day", Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"cron that never fires", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "0 0 31 2 *", Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"cron with run_at", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "* * * * *", RunAt: soon, Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"recipient_tz without local time", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"unknown zone", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Timezone: "Mars/Olympus", Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"no recipients", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: payloadTo()}, model.ErrInvalid},
		{"no body", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: noBody}, model.ErrInvalid},
		{"recipient zone on a one_off", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: withZone}, model.ErrInvalid},
		{"template without renderer", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: templated}, model.ErrInvalid},
		{"malformed sender", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: badZone}, model.ErrInvalid},
		{"malformed domain id", schedule.CreateInput{DomainID: "nope", Kind: model.ScheduleOneOff, RunAt: soon, Payload: payloadTo("a@example.org")}, model.ErrInvalid},
		{"sender outside the domain", schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: soon, Payload: otherDomain}, nil},
		{"unverified domain", schedule.CreateInput{DomainID: string(domainP), Kind: model.ScheduleOneOff, RunAt: soon, Payload: payloadTo("a@example.org")}, nil},
		{"another tenant's domain", schedule.CreateInput{DomainID: string(domainB), Kind: model.ScheduleOneOff, RunAt: soon, Payload: payloadTo("a@example.org")}, model.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := env.svc.Create(t.Context(), ownerA(), tc.input)
			if tc.want == nil {
				var rejection *model.RejectionError
				require.ErrorAs(t, err, &rejection)
				return
			}
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestCreateChecksTheCaller(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	input := schedule.CreateInput{DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: start.Add(time.Hour), Payload: payloadTo("a@example.org")}

	_, err := env.svc.Create(t.Context(), principalOf(orgA, model.ScopeSendRead), input)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Create(t.Context(), model.Principal{}, input)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	bound := ownerA()
	bound.DomainID = domainP
	_, err = env.svc.Create(t.Context(), bound, input)
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	restricted := ownerA()
	restricted.AllowedFrom = "other@acme.com"
	_, err = env.svc.Create(t.Context(), restricted, input)
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.DomainNotAligned, rejection.Reason)
}

func TestCreateReplaysTheSameIdempotencyKey(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	input := schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleOneOff, RunAt: start.Add(time.Hour), Payload: payloadTo("a@example.org"),
		IdempotencyKey: "create-1",
	}

	first, err := env.svc.Create(t.Context(), ownerA(), input)
	require.NoError(t, err)
	second, err := env.svc.Create(t.Context(), ownerA(), input)
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)

	input.RunAt = input.RunAt.Add(time.Hour)
	_, err = env.svc.Create(t.Context(), ownerA(), input)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)

	page, err := env.svc.List(t.Context(), ownerA(), model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
}

func TestCreateCronSkipsTheNonexistentLocalTime(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.clock.Set(time.Date(2026, 3, 7, 12, 0, 0, 0, time.UTC))

	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleCron, CronExpr: "30 2 * * *", Timezone: "America/New_York", Payload: payloadTo("a@example.org"),
	})

	require.NoError(t, err)
	// 02:30 does not exist on 2026-03-08 in New York: it runs after the gap, at 03:30 EDT.
	assert.Equal(t, time.Date(2026, 3, 8, 7, 30, 0, 0, time.UTC), created.NextRunAt)
	assert.Equal(t, "America/New_York", created.Timezone)
}

func TestCreateRecipientTimeZoneSlotsAcrossTheDateLine(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	payload := payloadTo("kiri@example.org", "tokyo@example.org", "berlin@example.org", "la@example.org", "default@example.org")
	payload.Recipients[0].Timezone = "Pacific/Kiritimati"
	payload.Recipients[1].Timezone = "Asia/Tokyo"
	payload.Recipients[2].Timezone = "Europe/Berlin"
	payload.Recipients[3].Timezone = "America/Los_Angeles"

	created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, LocalRunAt: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC),
		Timezone: "UTC", Payload: payload,
	})
	require.NoError(t, err)

	slots, err := env.svc.Slots(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	got := map[string]time.Time{}
	for _, slot := range slots {
		got[slot.Timezone] = slot.DueAt
	}
	assert.Equal(t, map[string]time.Time{
		"Pacific/Kiritimati":  time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC), // UTC+14: the evening before
		"Asia/Tokyo":          time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC),
		"Europe/Berlin":       time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC),
		"UTC":                 time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), // the default zone
		"America/Los_Angeles": time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC),
	}, got)
	assert.Equal(t, got["Pacific/Kiritimati"], created.NextRunAt)
	assert.Equal(t, time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC), created.LocalRunAt)
}

func TestCreateRecipientTimeZoneRefusesAZoneWhoseMomentPassed(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	payload := payloadTo("kiri@example.org", "la@example.org")
	payload.Recipients[0].Timezone = "Pacific/Kiritimati"
	payload.Recipients[1].Timezone = "America/Los_Angeles"

	// 09:00 on 15 December has passed in Kiritimati (it is already the 16th there) but not in Los Angeles.
	_, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
		DomainID: string(domainA), Kind: model.ScheduleRecipientTZ, LocalRunAt: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC), Payload: payload,
	})

	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Contains(t, err.Error(), "Pacific/Kiritimati")
}

func TestReadsAreTenantScoped(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.createOneOff(start.Add(time.Hour), "a@example.org")

	_, err := env.svc.Get(t.Context(), principalOf(orgB), string(created.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.Slots(t.Context(), principalOf(orgB), string(created.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := env.svc.List(t.Context(), principalOf(orgB), model.PageRequest{Size: 10})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	_, err = env.svc.Get(t.Context(), principalOf(orgA, model.ScopeSendTx), string(created.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Get(t.Context(), ownerA(), "bad")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.List(t.Context(), model.Principal{}, model.PageRequest{Size: 10})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestNewRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := schedule.New(schedule.Deps{})
	require.Error(t, err)
}
