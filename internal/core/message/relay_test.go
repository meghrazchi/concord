package message_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const mailboxAddress = "ana@acme.com"

// fakeSenders is a SenderDirectory with one mailbox.
type fakeSenders struct {
	mailboxes map[string]inbox.Sender
	resolve   error
}

func newFakeSenders() *fakeSenders {
	return &fakeSenders{
		mailboxes: map[string]inbox.Sender{
			mailboxAddress:        {OrgID: orgA, MailboxID: "mbx_1", Address: mailboxAddress},
			"ana@pending.acme.io": {OrgID: orgA, MailboxID: "mbx_2", Address: "ana@pending.acme.io"},
		},
	}
}

func (f *fakeSenders) ResolveSender(_ context.Context, address string) (inbox.Sender, error) {
	if f.resolve != nil {
		return inbox.Sender{}, f.resolve
	}
	if sender, ok := f.mailboxes[address]; ok {
		return sender, nil
	}
	return inbox.Sender{}, model.ErrNotFound
}

// fakeOrgs reads organizations from a fixed set; it fails when err is set.
type fakeOrgs struct {
	tier model.TrustTier
	err  error
}

func (f fakeOrgs) GetOrganization(_ context.Context, id model.OrgID) (model.Organization, error) {
	return model.Organization{ID: id, TrustTier: f.tier}, f.err
}

func relayFixture(t *testing.T, senders message.SenderDirectory, orgs message.OrganizationReader) *fixture {
	t.Helper()
	fixture := newFixture(t)
	fixture.svc.EnableRelay(senders, orgs)
	// info@acme.com is an alias that delivers to ana; team@ to someone else.
	require.NoError(t, fixture.store.CreateAlias(t.Context(), orgA, model.Alias{
		ID: model.NewAliasID(model.UUID{1}), OrgID: orgA, DomainID: domA, LocalPart: "info", Targets: []string{mailboxAddress}, CreatedAt: epoch,
	}))
	require.NoError(t, fixture.store.CreateAlias(t.Context(), orgA, model.Alias{
		ID: model.NewAliasID(model.UUID{2}), OrgID: orgA, DomainID: domA, LocalPart: "team", Targets: []string{"bob@acme.com"}, CreatedAt: epoch,
	}))
	return fixture
}

func relayRaw(from string) string {
	return "From: Ana <" + from + ">\r\nTo: bob@example.org\r\nSubject: Hello\r\nMessage-ID: <rel-1@acme.com>\r\n" +
		"Date: Sat, 05 Dec 2026 09:59:00 +0000\r\n\r\nHi Bob.\r\n"
}

func relayEnvelope() message.RelayEnvelope {
	return message.RelayEnvelope{MailFrom: mailboxAddress, RcptTo: []string{"bob@example.org"}, IdempotencyKey: "<rel-1@acme.com>"}
}

func TestRelayAcceptedForTheMailboxOrganization(t *testing.T) {
	t.Parallel()
	fixture := relayFixture(t, newFakeSenders(), fakeOrgs{tier: model.TrustVerified})
	body := relayRaw(mailboxAddress)

	// No principal in the context: the organization comes from the mailbox.
	res, err := fixture.svc.RelayMessage(t.Context(), relayEnvelope(), strings.NewReader(body))
	require.NoError(t, err)
	require.Len(t, res.Recipients, 1)
	assert.Equal(t, model.RecipientQueued, res.Recipients[0].Status)
	assert.Equal(t, body, fixture.blob(t, res.MessageID))
	assert.Len(t, fixture.outbox(t), 1)

	stored, err := fixture.svc.GetMessage(rpc.WithPrincipal(t.Context(), principal(orgA, credA, model.CredentialLive)), string(res.MessageID))
	require.NoError(t, err)
	assert.Equal(t, model.SourceSMTP, stored.Source)
	assert.Equal(t, mailboxAddress, stored.From)
	assert.Equal(t, model.StreamTransactional, stored.Stream)
	_, err = fixture.svc.GetMessage(ctxB(t), string(res.MessageID))
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot see the message")

	again, err := fixture.svc.RelayMessage(t.Context(), relayEnvelope(), strings.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, res, again, "a repeated relay is idempotent")
}

func TestRelayAliasFromAllowed(t *testing.T) {
	t.Parallel()
	fixture := relayFixture(t, newFakeSenders(), fakeOrgs{tier: model.TrustVerified})
	_, err := fixture.svc.RelayMessage(t.Context(), relayEnvelope(), strings.NewReader(relayRaw("info@acme.com")))
	require.NoError(t, err)
}

func TestRelayRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		prepare func(*fakeSenders, *fakeOrgs, *message.RelayEnvelope)
		from    string
		want    reason.Reason
	}{
		{"unknown mailbox", func(_ *fakeSenders, _ *fakeOrgs, env *message.RelayEnvelope) { env.MailFrom = "ghost@acme.com" }, mailboxAddress, reason.UnauthorizedScope},
		{"From not allowed", func(*fakeSenders, *fakeOrgs, *message.RelayEnvelope) {}, "boss@acme.com", reason.UnauthorizedScope},
		{"alias of another mailbox", func(*fakeSenders, *fakeOrgs, *message.RelayEnvelope) {}, "team@acme.com", reason.UnauthorizedScope},
		{"From of another organization", func(*fakeSenders, *fakeOrgs, *message.RelayEnvelope) {}, "ceo@globex.com", reason.UnauthorizedScope},
		{"suspended organization", func(_ *fakeSenders, orgs *fakeOrgs, _ *message.RelayEnvelope) { orgs.tier = model.TrustSuspended }, mailboxAddress, reason.SendingPaused},
		{"policy rejection propagates", func(_ *fakeSenders, _ *fakeOrgs, env *message.RelayEnvelope) { env.MailFrom = "ana@pending.acme.io" }, "ana@pending.acme.io", reason.DomainNotVerified},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			senders, orgs, env := newFakeSenders(), fakeOrgs{tier: model.TrustVerified}, relayEnvelope()
			tc.prepare(senders, &orgs, &env)
			fixture := relayFixture(t, senders, orgs)
			_, err := fixture.svc.RelayMessage(t.Context(), env, strings.NewReader(relayRaw(tc.from)))
			requireReason(t, err, tc.want)
			assert.Empty(t, fixture.outbox(t), "nothing is queued")
		})
	}
}

func TestRelayDependencyFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("store down")
	cases := []struct {
		name    string
		senders func(*fakeSenders)
		orgs    fakeOrgs
	}{
		{"resolving the sender fails", func(s *fakeSenders) { s.resolve = boom }, fakeOrgs{tier: model.TrustVerified}},
		{"reading the organization fails", func(*fakeSenders) {}, fakeOrgs{err: boom}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			senders := newFakeSenders()
			tc.senders(senders)
			fixture := relayFixture(t, senders, tc.orgs)
			_, err := fixture.svc.RelayMessage(t.Context(), relayEnvelope(), strings.NewReader(relayRaw(mailboxAddress)))
			require.ErrorIs(t, err, boom, "an outage is never reported as a refusal of the sender")
		})
	}
}

func TestRelayInputErrors(t *testing.T) {
	t.Parallel()
	fixture := relayFixture(t, newFakeSenders(), fakeOrgs{tier: model.TrustVerified})
	env := relayEnvelope()
	env.MailFrom = "not an address"
	_, err := fixture.svc.RelayMessage(t.Context(), env, strings.NewReader(relayRaw(mailboxAddress)))
	require.ErrorIs(t, err, model.ErrInvalid)

	env = relayEnvelope()
	env.IdempotencyKey = ""
	_, err = fixture.svc.RelayMessage(t.Context(), env, strings.NewReader(relayRaw(mailboxAddress)))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestRelayNotConfigured(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, err := fixture.svc.RelayMessage(t.Context(), relayEnvelope(), strings.NewReader(relayRaw(mailboxAddress)))
	require.ErrorIs(t, err, model.ErrUnavailable)
}
