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

func createWithTemplate(env *fixture, kind model.ScheduleKind, payload model.SchedulePayload) (model.Schedule, error) {
	in := schedule.CreateInput{DomainID: string(domainA), Kind: kind, Payload: payload}
	switch kind {
	case model.ScheduleOneOff:
		in.RunAt = start.Add(time.Minute)
	case model.ScheduleCron:
		in.CronExpr = "* * * * *"
	case model.ScheduleRecipientTZ:
		in.LocalRunAt = time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	}
	return env.svc.Create(env.t.Context(), ownerA(), in)
}

func TestCreateAcceptsATemplatePayloadOfEveryKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.ScheduleKind{model.ScheduleOneOff, model.ScheduleCron, model.ScheduleRecipientTZ} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			templates := newFakeTemplates(orgA)
			env := newFixture(t, withTemplates(templates))

			created, err := createWithTemplate(env, kind, templatePayloadTo("a@example.org"))

			require.NoError(t, err)
			assert.Equal(t, "receipt", created.Payload.TemplateSlug)
			assert.Equal(t, 1, templates.checked)
		})
	}
}

func TestCreateRefusesATemplateThatCannotBeSent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		slug string
		org  model.OrgID // the organization that owns the template
	}{
		{"unknown or unpublished slug", "missing", orgA},
		{"another organization's template", "receipt", orgB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t, withTemplates(newFakeTemplates(tc.org)))
			payload := templatePayloadTo("a@example.org")
			payload.TemplateSlug = tc.slug

			_, err := createWithTemplate(env, model.ScheduleOneOff, payload)

			var rejection *model.RejectionError
			require.ErrorAs(t, err, &rejection)
			assert.Equal(t, reason.TemplateNotFound, rejection.Reason)
		})
	}
}

func TestCreateRefusesATemplateWhenTemplatesAreNotConfigured(t *testing.T) {
	t.Parallel()
	env := newFixture(t)

	_, err := createWithTemplate(env, model.ScheduleOneOff, templatePayloadTo("a@example.org"))

	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestARunPassesTheTemplateAndVariablesToTheSendPath(t *testing.T) {
	t.Parallel()
	env := newFixture(t, withTemplates(newFakeTemplates(orgA)))
	_, err := createWithTemplate(env, model.ScheduleOneOff, templatePayloadTo("a@example.org", "b@example.org"))
	require.NoError(t, err)
	env.clock.Advance(time.Minute)
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, 2, result.Sent)
	require.Len(t, env.sender.requests, 2)
	for _, req := range env.sender.requests {
		assert.Equal(t, "receipt", req.TemplateSlug)
		assert.Equal(t, map[string]any{"order_id": "1042"}, req.Variables)
		assert.Empty(t, req.Subject+req.Text+req.HTML, "the send path renders the content, not the schedule")
	}
}

func TestATemplateGoneBeforeTheRunFailsTheRunWithoutRetry(t *testing.T) {
	t.Parallel()
	env := newFixture(t, withTemplates(newFakeTemplates(orgA)))
	created, err := createWithTemplate(env, model.ScheduleOneOff, templatePayloadTo("a@example.org", "b@example.org"))
	require.NoError(t, err)
	env.sender.failWith = func(int, string) error { return model.Reject(reason.TemplateNotFound, "the template was not found") }
	env.clock.Advance(time.Minute)
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err, "a refusal is an outcome, not a crash")
	assert.Equal(t, model.RunFailed, result.Outcome)
	assert.Equal(t, string(reason.TemplateNotFound), result.Reason)
	assert.Equal(t, model.ScheduleCompleted, result.Status, "a one-off run is not repeated")
	done, err := env.svc.Get(t.Context(), ownerA(), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, string(reason.TemplateNotFound), done.LastRunReason)
}

func TestARecipientTimeZoneRunSendsOneTemplateMessagePerRecipient(t *testing.T) {
	t.Parallel()
	env := newFixture(t, withTemplates(newFakeTemplates(orgA)))
	payload := templatePayloadTo("berlin@example.org", "la@example.org")
	payload.Recipients[0].Timezone = "Europe/Berlin"
	payload.Recipients[1].Timezone = "America/Los_Angeles"
	_, err := createWithTemplate(env, model.ScheduleRecipientTZ, payload)
	require.NoError(t, err)
	env.clock.Set(time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC))
	claim := env.claimOne()

	result, err := env.svc.Execute(t.Context(), claim.OrgID, string(claim.ID), claim.Epoch)

	require.NoError(t, err)
	assert.Equal(t, 2, result.Sent)
	assert.ElementsMatch(t, []string{"berlin@example.org", "la@example.org"}, env.sender.recipients())
	for _, req := range env.sender.requests {
		assert.Equal(t, "receipt", req.TemplateSlug)
		assert.Len(t, req.To, 1)
	}
}
