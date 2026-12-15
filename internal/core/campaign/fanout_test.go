package campaign_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestFanOutSendsOnlyToSubscribedContactsThroughTheMarketingStream(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "yes", 3, model.ContactSubscribed)
	env.addContacts(env.audience, "wait", 2, model.ContactPending)
	env.addContacts(env.audience, "gone", 1, model.ContactUnsubscribed)
	env.addContacts(env.audience, "bounce", 1, model.ContactBounced)
	env.sender.suppressed["yes1@example.com"] = true
	created := env.scheduled()
	assert.Equal(t, model.CampaignScheduled, created.Status)

	result, err := env.runOnce()

	require.NoError(t, err)
	assert.Equal(t, model.RunPartial, result.Outcome, "the pending contacts were skipped")
	done := env.reload(created.ID)
	assert.Equal(t, model.CampaignCompleted, done.Status)
	assert.Equal(t, model.CampaignCounts{Total: 7, Sent: 2, Suppressed: 3, Skipped: 2}, done.Counts,
		"sent 2 of 3 subscribed (one address suppressed), unsubscribed and bounced counted as suppressed, pending skipped")
	assert.False(t, done.CompletedAt.IsZero())
	assert.Equal(t, 2, env.sender.acceptedCount())
	assert.Equal(t, 3, env.sender.callCount(), "contacts that cannot be mailed never reach the send path")

	for key, request := range env.sender.accepted {
		assert.Equal(t, model.StreamMarketing, request.Stream)
		assert.Equal(t, "spring-sale", request.TemplateSlug)
		assert.Equal(t, "Acme <news@acme.com>", request.From)
		assert.Contains(t, key, string(created.ID))
		assert.Contains(t, request.Tags, "campaign-"+string(created.ID))
		assert.Equal(t, "personal", request.Variables["offer"], "the contact's attributes win over the campaign's")
		assert.Equal(t, "acme", request.Variables["shop"], "campaign variables fill what the contact lacks")
		assert.Equal(t, request.To[0], request.Variables["email"])
		assert.Contains(t, request.Variables["first_name"], "Name")
	}
	for _, principal := range env.sender.principals {
		assert.Equal(t, model.CredentialScheduler, principal.Kind)
		assert.Equal(t, []model.Scope{model.ScopeSendMkt}, principal.Scopes, "a run sends with the marketing scope only")
		assert.Equal(t, domainA, principal.DomainID)
	}
}

func TestFanOutWalksASegmentAudience(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	filter, err := model.ParseSegmentFilter([]byte(`{"field":"email","op":"starts_with","value":"vip"}`))
	require.NoError(t, err)
	env.audience = env.newAudience(orgA, "vips", model.AudienceSegment, filter)
	env.addContacts(env.audience, "vip", 4, model.ContactSubscribed)
	env.addContacts(env.audience, "other", 3, model.ContactSubscribed)
	created := env.scheduled()

	_, err = env.runOnce()

	require.NoError(t, err)
	done := env.reload(created.ID)
	assert.Equal(t, int64(4), done.Counts.Sent, "only the contacts the segment selects")
	assert.Equal(t, int64(4), done.Counts.Total)
}

func TestFanOutOfAnEmptyAudienceCompletes(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	created := env.scheduled()

	result, err := env.runOnce()

	require.NoError(t, err)
	assert.Equal(t, model.RunSent, result.Outcome)
	assert.Equal(t, model.CampaignCompleted, env.reload(created.ID).Status)
}

func TestFanOutInBatchesAndResumesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	const contacts = 250
	env.addContacts(env.audience, "c", contacts, model.ContactSubscribed)
	created := env.scheduled()
	// The send path becomes unavailable at the 150th call, in the middle of
	// the second batch.
	env.sender.before = func(call int, _ *message.SendRequest) error {
		if call == 150 {
			return model.ErrUnavailable
		}
		return nil
	}

	_, err := env.runOnce()

	require.ErrorIs(t, err, model.ErrUnavailable)
	partial := env.reload(created.ID)
	assert.Equal(t, model.CampaignFanningOut, partial.Status)
	assert.Equal(t, int64(149), partial.Counts.Sent, "what was accepted before the failure is recorded")
	assert.Equal(t, 149, env.sender.acceptedCount())

	env.sender.before = nil
	env.clock.Advance(3 * time.Minute) // the lease of the crashed run ends
	result, err := env.runOnce()

	require.NoError(t, err)
	assert.Equal(t, model.RunSent, result.Outcome)
	done := env.reload(created.ID)
	assert.Equal(t, model.CampaignCompleted, done.Status)
	assert.Equal(t, model.CampaignCounts{Total: contacts, Sent: contacts}, done.Counts, "every contact counted once")
	assert.Equal(t, contacts, env.sender.acceptedCount(), "every contact accepted once")
	assert.Equal(t, contacts+1, env.sender.callCount(), "only the contact that failed was sent again")
}

func TestCreatingTheSameCampaignRunTwiceNeverSendsTwice(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 5, model.ContactSubscribed)
	created := env.scheduled()
	claims, err := env.schedules.ClaimDue(t.Context(), 10)
	require.NoError(t, err)
	_, err = env.schedules.Execute(t.Context(), claims[0].OrgID, string(claims[0].ID), claims[0].Epoch)
	require.NoError(t, err)

	again, err := env.schedules.Execute(t.Context(), claims[0].OrgID, string(claims[0].ID), claims[0].Epoch)

	require.NoError(t, err, "re-executing a completed run returns its result")
	assert.Equal(t, model.RunSent, again.Outcome)
	assert.Equal(t, 5, env.sender.callCount())
	assert.Equal(t, int64(5), env.reload(created.ID).Counts.Sent)
}

func TestQuotaPausesTheCampaignAndResumeContinues(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 10, model.ContactSubscribed)
	created := env.scheduled()
	exhausted := true
	env.sender.before = func(call int, _ *message.SendRequest) error {
		if exhausted && call == 4 {
			return model.Reject(reason.QuotaExceeded, "daily quota")
		}
		return nil
	}

	result, err := env.runOnce()

	require.NoError(t, err, "a pause is not a failure of the run")
	assert.Equal(t, string(reason.QuotaExceeded), result.Reason)
	paused := env.reload(created.ID)
	assert.Equal(t, model.CampaignPaused, paused.Status)
	assert.Equal(t, string(reason.QuotaExceeded), paused.FailureReason)
	assert.Equal(t, int64(3), paused.Counts.Sent, "the contact that met the quota is not recorded as skipped")

	exhausted = false
	resumed, err := env.svc.Resume(t.Context(), marketer(orgA), string(created.ID))
	require.NoError(t, err)
	assert.Equal(t, model.CampaignScheduled, resumed.Status)
	assert.NotEqual(t, created.ScheduleID, resumed.ScheduleID, "the run that paused itself completed its schedule, so Resume schedules a new one")
	assert.Empty(t, resumed.FailureReason)
	_, err = env.runOnce()
	require.NoError(t, err)
	done := env.reload(created.ID)
	assert.Equal(t, model.CampaignCompleted, done.Status)
	assert.Equal(t, int64(10), done.Counts.Sent)
	assert.Equal(t, 10, env.sender.acceptedCount())
}

func TestARefusalThatCondemnsTheCampaignFailsIt(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 20, model.ContactSubscribed)
	created := env.scheduled()
	env.sender.before = func(int, *message.SendRequest) error { return model.Reject(reason.TemplateNotFound, "gone") }

	result, err := env.runOnce()

	require.NoError(t, err)
	assert.Equal(t, string(reason.TemplateNotFound), result.Reason)
	failed := env.reload(created.ID)
	assert.Equal(t, model.CampaignFailed, failed.Status)
	assert.Equal(t, string(reason.TemplateNotFound), failed.FailureReason)
	assert.Less(t, env.sender.callCount(), 20, "the campaign stops after a few identical refusals instead of burning the audience")
	assert.Zero(t, failed.Counts.Sent)
}

func TestAContactSpecificRefusalSkipsOnlyThatContact(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 6, model.ContactSubscribed)
	created := env.scheduled()
	env.sender.before = func(_ int, req *message.SendRequest) error {
		if req.To[0] == "c2@example.com" {
			return model.Reject(reason.TemplateVariableMissing, "needs plan")
		}
		return nil
	}

	_, err := env.runOnce()

	require.NoError(t, err)
	done := env.reload(created.ID)
	assert.Equal(t, model.CampaignCompleted, done.Status)
	assert.Equal(t, model.CampaignCounts{Total: 6, Sent: 5, Skipped: 1}, done.Counts)
}

func TestARunThatKeepsFailingIsAbandonedAndFailsTheCampaign(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 3, model.ContactSubscribed)
	created := env.scheduled()
	env.sender.before = func(int, *message.SendRequest) error { return model.ErrUnavailable }

	var last error
	for attempt := 0; attempt <= model.MaxScheduleRunAttempts; attempt++ {
		_, last = env.runOnce()
		env.clock.Advance(3 * time.Minute)
	}

	require.NoError(t, last, "the last claim abandons the run")
	failed := env.reload(created.ID)
	assert.Equal(t, model.CampaignFailed, failed.Status)
	assert.Equal(t, string(reason.Unavailable), failed.FailureReason)
}

func TestADeletedAudienceFailsTheCampaignAtSendTime(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 3, model.ContactSubscribed)
	created := env.scheduled()
	require.NoError(t, env.store.DeleteAudience(t.Context(), orgA, env.audience.ID))

	_, err := env.runOnce()

	require.NoError(t, err)
	failed := env.reload(created.ID)
	assert.Equal(t, model.CampaignFailed, failed.Status)
	assert.Equal(t, string(reason.NotFound), failed.FailureReason)
	assert.Zero(t, env.sender.callCount())
}

func TestFanOutKeepsTheContactsOfEachOrganizationApart(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	env.addContacts(env.audience, "c", 3, model.ContactSubscribed)
	created := env.scheduled()

	_, err := env.runOnce()

	require.NoError(t, err)
	for _, request := range env.sender.accepted {
		assert.Contains(t, request.To[0], "@example.com")
	}
	_, err = env.store.GetCampaign(t.Context(), orgB, created.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Equal(t, 3, env.sender.acceptedCount(), fmt.Sprint("sent ", env.sender.acceptedCount()))
}
