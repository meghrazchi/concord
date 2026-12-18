package campaign_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestScheduleMovesADraftToScheduledOnce(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	draft := env.draft()
	sendAt := start.Add(time.Hour)

	scheduled, err := env.svc.Schedule(t.Context(), marketer(orgA), string(draft.ID), sendAt)
	require.NoError(t, err)
	assert.Equal(t, model.CampaignScheduled, scheduled.Status)
	assert.NotEmpty(t, scheduled.ScheduleID)

	again, err := env.svc.Schedule(t.Context(), marketer(orgA), string(draft.ID), sendAt)
	require.NoError(t, err, "a retried schedule is harmless")
	assert.Equal(t, scheduled.ScheduleID, again.ScheduleID, "no second schedule")
}

func TestScheduleRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		prepare func(env *fixture) (model.Principal, string)
		wantIs  error
	}{
		{
			name: "without send:mkt",
			prepare: func(env *fixture) (model.Principal, string) {
				return marketer(orgA, model.ScopeCampaignWrite, model.ScopeCampaignRead), string(env.draft().ID)
			},
			wantIs: model.ErrPermissionDenied,
		},
		{
			name: "a canceled campaign",
			prepare: func(env *fixture) (model.Principal, string) {
				canceled, err := env.svc.Cancel(env.t.Context(), marketer(orgA), string(env.draft().ID))
				require.NoError(env.t, err)
				return marketer(orgA), string(canceled.ID)
			},
			wantIs: model.ErrCampaignState,
		},
		{
			name: "another organization's campaign",
			prepare: func(env *fixture) (model.Principal, string) {
				return marketer(orgB), string(env.draft().ID)
			},
			wantIs: model.ErrNotFound,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t)
			principal, id := tt.prepare(env)
			_, err := env.svc.Schedule(t.Context(), principal, id, time.Time{})
			require.ErrorIs(t, err, tt.wantIs)
		})
	}
}

func TestScheduleRechecksTheTemplateAtSendTime(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	draft := env.draft()
	env.templates.published["spring-sale"] = false

	_, err := env.svc.Schedule(t.Context(), marketer(orgA), string(draft.ID), time.Time{})
	require.Error(t, err, "an unpublished template cannot be sent")
	assert.Equal(t, model.CampaignDraft, env.reload(draft.ID).Status, "the draft is unchanged")
}

func TestPauseAndResumeAScheduledCampaign(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	scheduled := env.scheduled()

	paused, err := env.svc.Pause(t.Context(), marketer(orgA), string(scheduled.ID))
	require.NoError(t, err)
	assert.Equal(t, model.CampaignPaused, paused.Status)

	pausedAgain, err := env.svc.Pause(t.Context(), marketer(orgA), string(scheduled.ID))
	require.NoError(t, err, "pausing a paused campaign is harmless")
	assert.Equal(t, model.CampaignPaused, pausedAgain.Status)

	resumed, err := env.svc.Resume(t.Context(), marketer(orgA), string(scheduled.ID))
	require.NoError(t, err)
	assert.Equal(t, model.CampaignScheduled, resumed.Status)
	assert.Equal(t, scheduled.ScheduleID, resumed.ScheduleID, "the paused schedule resumes, no new one")

	resumedAgain, err := env.svc.Resume(t.Context(), marketer(orgA), string(scheduled.ID))
	require.NoError(t, err, "resuming a scheduled campaign is harmless")
	assert.Equal(t, model.CampaignScheduled, resumedAgain.Status)
}

func TestPauseAndResumeRefuseADraft(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	draft := env.draft()

	_, err := env.svc.Pause(t.Context(), marketer(orgA), string(draft.ID))
	require.ErrorIs(t, err, model.ErrCampaignState)
	_, err = env.svc.Resume(t.Context(), marketer(orgA), string(draft.ID))
	require.ErrorIs(t, err, model.ErrCampaignState)
}

func TestLifecycleChangesNeedSendScope(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	scheduled := env.scheduled()
	readOnly := marketer(orgA, model.ScopeCampaignRead)

	_, err := env.svc.Pause(t.Context(), readOnly, string(scheduled.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Resume(t.Context(), readOnly, string(scheduled.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.Cancel(t.Context(), readOnly, string(scheduled.ID))
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	assert.Equal(t, model.CampaignScheduled, env.reload(scheduled.ID).Status)
}

func TestCancelEndsACampaignForGood(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		prepare func(env *fixture) model.Campaign
	}{
		{name: "a draft", prepare: func(env *fixture) model.Campaign { return env.draft() }},
		{name: "a scheduled campaign", prepare: func(env *fixture) model.Campaign { return env.scheduled() }},
		{name: "a paused campaign", prepare: func(env *fixture) model.Campaign {
			paused, err := env.svc.Pause(env.t.Context(), marketer(orgA), string(env.scheduled().ID))
			require.NoError(env.t, err)
			return paused
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t)
			current := tt.prepare(env)

			canceled, err := env.svc.Cancel(t.Context(), marketer(orgA), string(current.ID))
			require.NoError(t, err)
			assert.Equal(t, model.CampaignCanceled, canceled.Status)
			assert.False(t, canceled.CompletedAt.IsZero(), "a canceled campaign is finished")

			again, err := env.svc.Cancel(t.Context(), marketer(orgA), string(current.ID))
			require.NoError(t, err, "canceling a canceled campaign is harmless")
			assert.Equal(t, model.CampaignCanceled, again.Status)

			_, err = env.svc.Resume(t.Context(), marketer(orgA), string(current.ID))
			require.ErrorIs(t, err, model.ErrCampaignState, "a canceled campaign never resumes")
		})
	}
}

func TestACompletedCampaignCannotBePausedOrCanceled(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	scheduled := env.scheduled() // the fixture audience is empty: one run completes it
	_, err := env.runOnce()
	require.NoError(t, err)
	require.Equal(t, model.CampaignCompleted, env.reload(scheduled.ID).Status)

	_, err = env.svc.Pause(t.Context(), marketer(orgA), string(scheduled.ID))
	require.ErrorIs(t, err, model.ErrCampaignState)
	_, err = env.svc.Cancel(t.Context(), marketer(orgA), string(scheduled.ID))
	require.ErrorIs(t, err, model.ErrCampaignState)
}
