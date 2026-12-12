package inbox_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
)

// TestResolveAliasNamesItsDeliverableTargetMailboxes: an alias resolves to
// the active mailboxes of its targets (the ones the mail server delivers to),
// so concord-inbox can index the message under each of them.
func TestResolveAliasNamesItsDeliverableTargetMailboxes(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.enable(fixture.adminA, fixture.domA)
	fixture.enable(fixture.adminA, fixture.domA2)
	ana := fixture.mailbox(fixture.adminA, fixture.domA, "ana")
	bob := fixture.mailbox(fixture.adminA, fixture.domA, "bob")
	cyril := fixture.mailbox(fixture.adminA, fixture.domA, "cyril")
	other := fixture.mailbox(fixture.adminA, fixture.domA2, "tix")
	create := func(local string, targets ...string) {
		_, err := fixture.svc.CreateAlias(ctx, fixture.adminA, inbox.CreateAliasInput{DomainID: string(fixture.domA.ID), LocalPart: local, Targets: targets})
		require.NoError(t, err)
	}
	create("one", "ana@acme.example")
	create("many", "ana@acme.example", "bob@acme.example", "tix@tickets.acme.example")
	create("quiet", "cyril@acme.example", "bob@acme.example")

	off := false
	_, err := fixture.svc.UpdateMailbox(ctx, fixture.adminA, inbox.UpdateMailboxInput{DomainID: string(fixture.domA.ID), MailboxID: string(cyril.ID), Active: &off})
	require.NoError(t, err)
	resolve := func(address string) inbox.Resolution {
		res, err := fixture.svc.ResolveRecipient(ctx, address)
		require.NoError(t, err, address)
		return res
	}

	one := resolve("one@acme.example")
	assert.Equal(t, inbox.RecipientAlias, one.Kind)
	assert.Equal(t, []model.MailboxID{ana.ID}, one.AliasMailboxIDs, "one target")
	assert.Empty(t, one.MailboxID, "an alias is not a mailbox recipient")

	many := resolve("many@acme.example")
	assert.Equal(t, []model.MailboxID{ana.ID, bob.ID, other.ID}, many.AliasMailboxIDs, "several targets, across the organization's domains")
	assert.Equal(t, []model.MailboxID{ana.ID, bob.ID, other.ID}, resolve("many+tag@acme.example").AliasMailboxIDs, "a subaddress of the alias")

	assert.Equal(t, []model.MailboxID{bob.ID}, resolve("quiet@acme.example").AliasMailboxIDs, "an inactive target receives nothing")

	// A domain whose inbound mail is turned off no longer has accounts.
	_, err = fixture.svc.UpdateSettings(ctx, fixture.adminA, string(fixture.domA2.ID), false, "")
	require.NoError(t, err)
	assert.Equal(t, []model.MailboxID{ana.ID, bob.ID}, resolve("many@acme.example").AliasMailboxIDs, "a target of a domain without inbound mail is left out")

	assert.Empty(t, resolve("ana@acme.example").AliasMailboxIDs, "a mailbox recipient carries no alias targets")
}

// TestResolveCatchAllDeliversToNowhereWithoutActiveTargets: a catch-all
// whose targets cannot receive resolves as an alias with no mailbox, so
// nothing is indexed for the unknown addresses it takes.
func TestResolveCatchAllDeliversToNowhereWithoutActiveTargets(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.enable(fixture.adminA, fixture.domA)
	ana := fixture.mailbox(fixture.adminA, fixture.domA, "ana")
	_, err := fixture.svc.CreateAlias(ctx, fixture.adminA, inbox.CreateAliasInput{DomainID: string(fixture.domA.ID), LocalPart: "*", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)

	res, err := fixture.svc.ResolveRecipient(ctx, "whoever@acme.example")
	require.NoError(t, err)
	assert.Equal(t, inbox.RecipientAlias, res.Kind)
	assert.Equal(t, []model.MailboxID{ana.ID}, res.AliasMailboxIDs)

	off := false
	_, err = fixture.svc.UpdateMailbox(ctx, fixture.adminA, inbox.UpdateMailboxInput{DomainID: string(fixture.domA.ID), MailboxID: string(ana.ID), Active: &off})
	require.NoError(t, err)
	res, err = fixture.svc.ResolveRecipient(ctx, "whoever@acme.example")
	require.NoError(t, err)
	assert.Equal(t, inbox.RecipientAlias, res.Kind)
	assert.Empty(t, res.AliasMailboxIDs, "nothing to index: the message is delivered to nowhere")
}

// TestResolveAliasNeverNamesAnotherOrganizationsMailbox: the resolution of
// an alias of organization A names mailboxes of A only, even when
// organization B has a mailbox with the same address.
func TestResolveAliasNeverNamesAnotherOrganizationsMailbox(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.enable(fixture.adminA, fixture.domA)
	fixture.enable(fixture.adminB, fixture.domB)
	ana := fixture.mailbox(fixture.adminA, fixture.domA, "ana")
	fixture.mailbox(fixture.adminB, fixture.domB, "ana")
	_, err := fixture.svc.CreateAlias(ctx, fixture.adminA, inbox.CreateAliasInput{DomainID: string(fixture.domA.ID), LocalPart: "info", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)

	res, err := fixture.svc.ResolveRecipient(ctx, "info@acme.example")
	require.NoError(t, err)
	assert.Equal(t, fixture.orgA, res.OrgID)
	assert.Equal(t, []model.MailboxID{ana.ID}, res.AliasMailboxIDs)
}
