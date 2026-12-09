package inbox_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/inbox"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// senderFixture has acme.example with mailboxes ana, bob and a deactivated
// gone, the alias info -> ana, the alias team -> bob, and the catch-all -> ana;
// tickets.acme.example (inbound not enabled) and globex.example (another
// organization) have the mailbox ana too.
func senderFixture(t *testing.T) *fixture {
	t.Helper()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.enable(fixture.adminA, fixture.domA)
	fixture.enable(fixture.adminB, fixture.domB)
	fixture.mailbox(fixture.adminA, fixture.domA, "ana")
	fixture.mailbox(fixture.adminA, fixture.domA, "bob")
	fixture.mailbox(fixture.adminB, fixture.domB, "ana")
	gone := fixture.mailbox(fixture.adminA, fixture.domA, "gone")
	inactive := false
	_, err := fixture.svc.UpdateMailbox(ctx, fixture.adminA, inbox.UpdateMailboxInput{
		DomainID: string(fixture.domA.ID), MailboxID: string(gone.ID), Active: &inactive,
	})
	require.NoError(t, err)
	for local, target := range map[string]string{"info": "ana@acme.example", "team": "bob@acme.example", "*": "ana@acme.example"} {
		_, err = fixture.svc.CreateAlias(ctx, fixture.adminA, inbox.CreateAliasInput{
			DomainID: string(fixture.domA.ID), LocalPart: local, Targets: []string{target},
		})
		require.NoError(t, err)
	}
	return fixture
}

func TestResolveSender(t *testing.T) {
	t.Parallel()
	fixture := senderFixture(t)

	for _, address := range []string{"ana@acme.example", "ANA@Acme.Example"} {
		sender, err := fixture.svc.ResolveSender(t.Context(), address)
		require.NoError(t, err, address)
		assert.Equal(t, fixture.orgA, sender.OrgID, "the organization comes from the mailbox's domain")
		assert.Equal(t, "ana@acme.example", sender.Address)
		assert.NotEmpty(t, sender.MailboxID)
	}

	other, err := fixture.svc.ResolveSender(t.Context(), "ana@globex.example")
	require.NoError(t, err)
	assert.Equal(t, fixture.orgB, other.OrgID)

	notFound := []string{
		"nobody@acme.example",      // unknown mailbox
		"gone@acme.example",        // deactivated mailbox
		"info@acme.example",        // an alias is not a login
		"ana@tickets.acme.example", // inbound not enabled on the domain
		"ana@unknown.example",      // unknown domain
		"not-an-address",           // malformed
		"",                         // empty
		"ana+news@acme.example",    // sub-addresses are not mailboxes
		"a b@acme.example",         // invalid local part
	}
	for _, address := range notFound {
		_, err := fixture.svc.ResolveSender(t.Context(), address)
		require.ErrorIs(t, err, model.ErrNotFound, address)
	}
}

func TestCanSendAs(t *testing.T) {
	t.Parallel()
	fixture := senderFixture(t)
	ana, err := fixture.svc.ResolveSender(t.Context(), "ana@acme.example")
	require.NoError(t, err)

	cases := []struct {
		name string
		from string
		want bool
	}{
		{"own address", "ana@acme.example", true},
		{"own address in capitals", "Ana@ACME.example", true},
		{"alias targeting the mailbox", "info@acme.example", true},
		{"alias targeting another mailbox", "team@acme.example", false},
		{"another mailbox", "bob@acme.example", false},
		{"catch-all is no identity", "anything@acme.example", false},
		{"literal catch-all local part", "*@acme.example", false},
		{"same local part in another organization", "ana@globex.example", false},
		{"unknown domain", "ana@unknown.example", false},
		{"malformed", "not-an-address", false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		allowed, err := fixture.svc.CanSendAs(t.Context(), ana, tc.from)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, allowed, tc.name)
	}
}

// failingLookups fails the lookups CanSendAs and ResolveSender make.
type failingLookups struct {
	ports.InboxStore
	settings, mailbox, alias bool
}

func (f failingLookups) GetInboundSettings(ctx context.Context, org model.OrgID, domain model.DomainID) (model.InboundSettings, error) {
	if f.settings {
		return model.InboundSettings{}, model.ErrUnavailable
	}
	return f.InboxStore.GetInboundSettings(ctx, org, domain)
}

func (f failingLookups) GetMailboxByLocalPart(ctx context.Context, org model.OrgID, domain model.DomainID, local string) (model.Mailbox, error) {
	if f.mailbox {
		return model.Mailbox{}, model.ErrUnavailable
	}
	return f.InboxStore.GetMailboxByLocalPart(ctx, org, domain, local)
}

func (f failingLookups) GetAliasByLocalPart(ctx context.Context, org model.OrgID, domain model.DomainID, local string) (model.Alias, error) {
	if f.alias {
		return model.Alias{}, model.ErrUnavailable
	}
	return f.InboxStore.GetAliasByLocalPart(ctx, org, domain, local)
}

// failingDomains fails every domain lookup by name.
type failingDomains struct{ ports.DomainStore }

func (failingDomains) LookupDomainByName(context.Context, string) (model.Domain, error) {
	return model.Domain{}, model.ErrUnavailable
}

func TestSenderStoreFailuresAreNotRefusals(t *testing.T) {
	t.Parallel()
	fixture := senderFixture(t)
	stores := fixture.mem.Stores()
	km, err := keysmemory.New(nil)
	require.NoError(t, err)
	build := func(in ports.InboxStore, domains ports.DomainStore) *inbox.Service {
		clk := clock.NewManual(epoch)
		ids := idgen.New(clk)
		svc, err := inbox.New(inbox.Deps{
			Inbox: in, Domains: domains, Tx: fixture.mem, Idempotency: stores.Idempotency, Keys: km,
			Resolver: static.New(), IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
		})
		require.NoError(t, err)
		return svc
	}
	ana := inbox.Sender{OrgID: fixture.orgA, Address: "ana@acme.example"}

	for name, svc := range map[string]*inbox.Service{
		"settings": build(failingLookups{InboxStore: stores.Inbox, settings: true}, stores.Domains),
		"mailbox":  build(failingLookups{InboxStore: stores.Inbox, mailbox: true}, stores.Domains),
		"domain":   build(stores.Inbox, failingDomains{stores.Domains}),
	} {
		_, err := svc.ResolveSender(t.Context(), "ana@acme.example")
		require.ErrorIs(t, err, model.ErrUnavailable, name)
	}
	_, err = build(failingLookups{InboxStore: stores.Inbox, alias: true}, stores.Domains).CanSendAs(t.Context(), ana, "info@acme.example")
	require.ErrorIs(t, err, model.ErrUnavailable, "alias")
	_, err = build(stores.Inbox, failingDomains{stores.Domains}).CanSendAs(t.Context(), ana, "info@acme.example")
	require.ErrorIs(t, err, model.ErrUnavailable, "domain")
	// The mailbox's own address needs no lookup, so a store outage cannot
	// refuse it.
	allowed, err := build(stores.Inbox, failingDomains{stores.Domains}).CanSendAs(t.Context(), ana, "ana@acme.example")
	require.NoError(t, err)
	assert.True(t, allowed)
}
