package message_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func schedulerPrincipal(scopes ...model.Scope) model.Principal {
	return model.Principal{OrgID: orgA, Kind: model.CredentialScheduler, DomainID: domA, Scopes: scopes}
}

func TestSendScheduledUsesTheNormalPathWithTheSchedulerSource(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	req := request()

	res, err := fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendTx), req)
	require.NoError(t, err)

	stored, err := fixture.svc.GetMessage(ctxA(t), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.SourceScheduler, stored.Source)
	assert.Equal(t, domA, stored.DomainID)

	again, err := fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendTx), req)
	require.NoError(t, err)
	assert.Equal(t, res.MessageID, again.MessageID, "the same idempotency key replays the first send")
}

func TestSendScheduledStillPassesPolicy(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	req := request()
	req.From = "Acme <billing@globex.com>" // not the principal's organization's domain

	_, err := fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendTx), req)

	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.UnauthorizedScope, rejection.Reason, "the binding gate keeps the schedule to its domain")
}

func TestSendScheduledNeedsAnOrganizationAndTheStreamScope(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)

	_, err := fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendRead), request())
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fixture.svc.SendScheduled(t.Context(), model.Principal{Kind: model.CredentialScheduler, Scopes: []model.Scope{model.ScopeSendTx}}, request())
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	bad := request()
	bad.Stream = "carrier-pigeon"
	_, err = fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendTx), bad)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestValidateAppliesTheSendRules(t *testing.T) {
	t.Parallel()
	require.NoError(t, message.Validate(request()))

	empty := request()
	empty.To, empty.Cc, empty.Bcc = nil, nil, nil
	require.ErrorIs(t, message.Validate(empty), model.ErrInvalid)
}

func TestSendScheduledRendersATemplatePerRecipientAndStillPassesPolicy(t *testing.T) {
	t.Parallel()
	renderer := &fakeRenderer{}
	fixture := newFixture(t, withDeps(func(d *message.Deps) { d.Templates = renderer }))
	principal := schedulerPrincipal(model.ScopeSendTx)

	for _, to := range []string{"a@example.org", "b@example.org"} {
		req := templated()
		req.To, req.IdempotencyKey = []string{to}, "sch-"+to
		res, err := fixture.svc.SendScheduled(t.Context(), principal, req)
		require.NoError(t, err)
		assert.Contains(t, fixture.blob(t, res.MessageID), "Subject: Order 1042")
	}
	assert.Equal(t, 2, renderer.calls, "one render per recipient, in the send path")
	assert.Equal(t, model.StreamTransactional, renderer.stream)

	foreign := templated()
	foreign.From, foreign.IdempotencyKey = "Acme <billing@globex.com>", "sch-foreign"
	_, err := fixture.svc.SendScheduled(t.Context(), principal, foreign)
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestSendScheduledRefusesATemplateThatIsGone(t *testing.T) {
	t.Parallel()
	renderer := &fakeRenderer{failure: model.Reject(reason.TemplateNotFound, "the template was not found")}
	fixture := newFixture(t, withDeps(func(d *message.Deps) { d.Templates = renderer }))

	_, err := fixture.svc.SendScheduled(t.Context(), schedulerPrincipal(model.ScopeSendTx), templated())

	requireReason(t, err, reason.TemplateNotFound)
	assert.Empty(t, fixture.outbox(t))
}
