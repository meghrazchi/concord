package porttest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newMailbox(t *testing.T, d model.Domain, local string, n int) model.Mailbox {
	t.Helper()
	return model.Mailbox{
		ID: model.NewMailboxID(newUUID(t)), OrgID: d.OrgID, DomainID: d.ID, LocalPart: local,
		QuotaBytes: model.DefaultMailboxQuota, Active: true, Status: model.MailboxProvisioning,
		CreatedAt: at(n), UpdatedAt: at(n),
	}
}

func newAlias(t *testing.T, d model.Domain, local string, n int) model.Alias {
	t.Helper()
	return model.Alias{
		ID: model.NewAliasID(newUUID(t)), OrgID: d.OrgID, DomainID: d.ID, LocalPart: local,
		Targets: []string{"ana@" + d.Name, "bo@" + d.Name}, CreatedAt: at(n),
	}
}

func newRoute(t *testing.T, d model.Domain, pattern string, n int) model.InboundRoute {
	t.Helper()
	return model.InboundRoute{
		ID: model.NewInboundRouteID(newUUID(t)), OrgID: d.OrgID, DomainID: d.ID, Pattern: pattern,
		WebhookURL: "https://hooks.example.com/mail", StripReplies: true, SecretSealed: []byte("sealed-secret"),
		CreatedAt: at(n),
	}
}

func enable(t *testing.T, s ports.Stores, d model.Domain, shard string, on bool) {
	t.Helper()
	require.NoError(t, s.Inbox.PutInboundSettings(t.Context(), d.OrgID, model.InboundSettings{
		OrgID: d.OrgID, DomainID: d.ID, Enabled: on, Shard: shard, UpdatedAt: at(5),
	}))
}

// RunInboxStoreSuite runs the ports.InboxStore contract.
func RunInboxStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	for name, run := range map[string]func(*testing.T, TxFactory){
		"InboundSettings":        inboxInboundSettings,
		"ListInboundDomains":     inboxListInboundDomains,
		"Mailboxes":              inboxMailboxes,
		"ConcurrentMailboxLimit": inboxConcurrentMailboxLimit,
		"MailboxUpdateAndStatus": inboxMailboxUpdateAndStatus,
		"MailboxListAndDelete":   inboxMailboxListAndDelete,
		"Aliases":                inboxAliases,
		"InboundRoutes":          inboxInboundRoutes,
		"AppPasswords":           inboxAppPasswords,
		"MailboxShares":          inboxMailboxShares,
		"MailboxRetention":       inboxMailboxRetention,
		"MailboxDataRequests":    inboxMailboxDataRequests,
		"RacingAddressClaims":    inboxRacingAddressClaims,
		"TenantTransaction":      inboxTenantTransaction,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run(t, newDriver)
		})
	}
}

func inboxInboundSettings(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)

	_, err := stores.Inbox.GetInboundSettings(ctx, org.ID, domain.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "never set")

	enable(t, stores, domain, "default", true)
	got, err := stores.Inbox.GetInboundSettings(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.True(t, got.Enabled)
	assert.Equal(t, "default", got.Shard)
	assert.Equal(t, domain.ID, got.DomainID)
	assert.Equal(t, org.ID, got.OrgID)
	sameTime(t, at(5), got.UpdatedAt)

	require.NoError(t, stores.Inbox.PutInboundSettings(ctx, org.ID, model.InboundSettings{
		OrgID: org.ID, DomainID: domain.ID, Enabled: false, Shard: "eu-1", UpdatedAt: at(9),
	}))
	got, err = stores.Inbox.GetInboundSettings(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.False(t, got.Enabled)
	assert.Equal(t, "eu-1", got.Shard)
	sameTime(t, at(9), got.UpdatedAt)

	_, err = stores.Inbox.GetInboundSettings(ctx, other.ID, domain.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "another organization")
	err = stores.Inbox.PutInboundSettings(ctx, other.ID, model.InboundSettings{
		OrgID: other.ID, DomainID: domain.ID, Enabled: true, Shard: "default", UpdatedAt: at(9),
	})
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's domain")
	for name, st := range map[string]model.InboundSettings{
		"shard":   {OrgID: org.ID, DomainID: domain.ID, Shard: "EU 1", UpdatedAt: at(9)},
		"time":    {OrgID: org.ID, DomainID: domain.ID, Shard: "default"},
		"tenant":  {OrgID: other.ID, DomainID: domain.ID, Shard: "default", UpdatedAt: at(9)},
		"no dom":  {OrgID: org.ID, Shard: "default", UpdatedAt: at(9)},
		"no org":  {DomainID: domain.ID, Shard: "default", UpdatedAt: at(9)},
		"too big": {OrgID: org.ID, DomainID: domain.ID, Shard: "a123456789012345678901234567890123", UpdatedAt: at(9)},
	} {
		require.ErrorIs(t, stores.Inbox.PutInboundSettings(ctx, org.ID, st), model.ErrInvalid, name)
	}
}

func inboxListInboundDomains(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, tx := newDriver(t)
	ctx := t.Context()
	shard := unique("s")
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	want := make([]model.DomainID, 0, 4)
	for i := range 3 {
		d := storedDNSDomain(ctx, t, stores, orgA.ID, i)
		enable(t, stores, d, shard, true)
		want = append(want, d.ID)
	}
	db := storedDNSDomain(ctx, t, stores, orgB.ID, 4)
	enable(t, stores, db, shard, true)
	want = append(want, db.ID)
	off := storedDNSDomain(ctx, t, stores, orgB.ID, 5)
	enable(t, stores, off, shard, false)
	elsewhere := storedDNSDomain(ctx, t, stores, orgB.ID, 6)
	enable(t, stores, elsewhere, unique("s"), true)

	all, err := stores.Inbox.ListInboundDomains(ctx, shard, "", 1000)
	require.NoError(t, err)
	got := make([]model.DomainID, len(all))
	for i, d := range all {
		got[i] = d.DomainID
		assert.NotEmpty(t, d.Name)
		assert.NotEmpty(t, d.OrgID)
	}
	assert.ElementsMatch(t, want, got)
	for i := 1; i < len(got); i++ {
		assert.Less(t, string(got[i-1]), string(got[i]), "ordered by domain ID")
	}
	for _, d := range all {
		if d.DomainID == db.ID {
			assert.Equal(t, orgB.ID, d.OrgID)
			assert.Equal(t, db.Name, d.Name)
		}
	}

	first, err := stores.Inbox.ListInboundDomains(ctx, shard, "", 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	rest, err := stores.Inbox.ListInboundDomains(ctx, shard, first[1].DomainID, 1000)
	require.NoError(t, err)
	assert.Len(t, rest, 2)
	assert.Equal(t, all[2:], rest)

	none, err := stores.Inbox.ListInboundDomains(ctx, unique("s"), "", 10)
	require.NoError(t, err)
	assert.Empty(t, none)

	for name, args := range map[string]struct {
		shard string
		after model.DomainID
		limit int
	}{
		"shard":       {"Bad Shard", "", 10},
		"limit zero":  {shard, "", 0},
		"limit large": {shard, "", 1001},
		"after":       {shard, "dom_bad", 10},
	} {
		_, err := stores.Inbox.ListInboundDomains(ctx, args.shard, args.after, args.limit)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}

	err = tx.InTenantTx(ctx, orgB.ID, func(ctx context.Context, txs ports.Stores) error {
		in, err := txs.Inbox.ListInboundDomains(ctx, shard, "", 1000)
		require.NoError(t, err)
		require.Len(t, in, 1, "a tenant transaction sees only its organization")
		assert.Equal(t, db.ID, in[0].DomainID)
		return nil
	})
	require.NoError(t, err)
}

func inboxMailboxes(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	owner := model.NewUserID(newUUID(t))

	mailbox := newMailbox(t, domain, "ana", 2)
	mailbox.OwnerUserID = owner
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, mailbox))

	got, err := stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, mailbox.ID)
	require.NoError(t, err)
	assert.Equal(t, mailbox.ID, got.ID)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, domain.ID, got.DomainID)
	assert.Equal(t, "ana", got.LocalPart)
	assert.Equal(t, model.DefaultMailboxQuota, got.QuotaBytes)
	assert.Equal(t, owner, got.OwnerUserID)
	assert.True(t, got.Active)
	assert.Equal(t, model.MailboxProvisioning, got.Status)
	assert.Empty(t, got.StatusReason)
	sameTime(t, at(2), got.CreatedAt)
	sameTime(t, at(2), got.UpdatedAt)

	byLP, err := stores.Inbox.GetMailboxByLocalPart(ctx, org.ID, domain.ID, "ana")
	require.NoError(t, err)
	assert.Equal(t, mailbox.ID, byLP.ID)
	_, err = stores.Inbox.GetMailboxByLocalPart(ctx, org.ID, domain.ID, "nobody")
	require.ErrorIs(t, err, model.ErrNotFound)

	dup := newMailbox(t, domain, "ana", 3)
	require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, org.ID, dup), model.ErrConflict, "address taken")
	again := newMailbox(t, domain, "zed", 3)
	again.ID = mailbox.ID
	require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, org.ID, again), model.ErrConflict, "id taken")

	// Another organization sees nothing and cannot create on the domain.
	_, err = stores.Inbox.GetMailbox(ctx, other.ID, domain.ID, mailbox.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Inbox.GetMailboxByLocalPart(ctx, other.ID, domain.ID, "ana")
	require.ErrorIs(t, err, model.ErrNotFound)
	foreign := newMailbox(t, domain, "eve", 3)
	foreign.OrgID = other.ID
	require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, other.ID, foreign), model.ErrNotFound)
	page, err := stores.Inbox.ListMailboxes(ctx, other.ID, domain.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	_, err = stores.Inbox.UpdateMailbox(ctx, other.ID, got)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, stores.Inbox.DeleteMailbox(ctx, other.ID, domain.ID, mailbox.ID), model.ErrNotFound)
	_, err = stores.Inbox.SetMailboxStatus(ctx, other.ID, mailbox.ID, model.MailboxStatusReport{Status: model.MailboxActive, ObservedUpdatedAt: at(2)})
	require.ErrorIs(t, err, model.ErrNotFound)

	// Wrong domain and malformed IDs are not found.
	d2 := storedDNSDomain(ctx, t, stores, org.ID, 4)
	_, err = stores.Inbox.GetMailbox(ctx, org.ID, d2.ID, mailbox.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, "mbx_bad")
	require.ErrorIs(t, err, model.ErrNotFound)

	// The same local part on another domain is free.
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d2, "ana", 5)))

	// The count is of the organization, across its domains, and no other's.
	count, err := stores.Inbox.CountMailboxes(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	count, err = stores.Inbox.CountMailboxes(ctx, other.ID)
	require.NoError(t, err)
	assert.Zero(t, count)

	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return stores.Inbox.CreateMailbox(ctx, tenant, newMailbox(t, domain, unique("u"), 6))
	})
	for name, mutate := range map[string]func(m *model.Mailbox){
		"local":   func(m *model.Mailbox) { m.LocalPart = "Ana" },
		"star":    func(m *model.Mailbox) { m.LocalPart = "*" },
		"quota":   func(m *model.Mailbox) { m.QuotaBytes = 1 },
		"status":  func(m *model.Mailbox) { m.Status = "gone" },
		"reason":  func(m *model.Mailbox) { m.StatusReason = model.MailboxRejected },
		"failed":  func(m *model.Mailbox) { m.Status = model.MailboxFailed },
		"owner":   func(m *model.Mailbox) { m.OwnerUserID = "usr_bad" },
		"created": func(m *model.Mailbox) { m.CreatedAt = time.Time{} },
	} {
		bad := newMailbox(t, domain, unique("u"), 7)
		mutate(&bad)
		require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxMailboxUpdateAndStatus(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	mailbox := newMailbox(t, domain, "ana", 2)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, mailbox))

	applied, err := stores.Inbox.SetMailboxStatus(ctx, org.ID, mailbox.ID, model.MailboxStatusReport{
		Status: model.MailboxFailed, Reason: model.MailboxRejected, ObservedUpdatedAt: at(2),
	})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err := stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, mailbox.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxFailed, got.Status)
	assert.Equal(t, model.MailboxRejected, got.StatusReason)
	sameTime(t, at(2), got.UpdatedAt, "a status report does not move updated_at")

	owner := model.NewUserID(newUUID(t))
	upd := got
	upd.QuotaBytes, upd.Active, upd.OwnerUserID, upd.UpdatedAt = model.MinMailboxQuota, false, owner, at(8)
	upd.LocalPart = "ignored"
	after, err := stores.Inbox.UpdateMailbox(ctx, org.ID, upd)
	require.NoError(t, err)
	assert.Equal(t, model.MinMailboxQuota, after.QuotaBytes)
	assert.False(t, after.Active)
	assert.Equal(t, owner, after.OwnerUserID)
	assert.Equal(t, "ana", after.LocalPart)
	assert.Equal(t, model.MailboxProvisioning, after.Status)
	assert.Empty(t, after.StatusReason)
	sameTime(t, at(8), after.UpdatedAt)
	sameTime(t, at(2), after.CreatedAt)

	applied, err = stores.Inbox.SetMailboxStatus(ctx, org.ID, mailbox.ID, model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(2),
	})
	require.NoError(t, err)
	assert.False(t, applied, "a report about an older version changes nothing")
	got, err = stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, mailbox.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxProvisioning, got.Status)

	applied, err = stores.Inbox.SetMailboxStatus(ctx, org.ID, mailbox.ID, model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(8),
	})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, mailbox.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxActive, got.Status)

	upd.OwnerUserID = ""
	upd.UpdatedAt = at(9)
	after, err = stores.Inbox.UpdateMailbox(ctx, org.ID, upd)
	require.NoError(t, err)
	assert.Empty(t, after.OwnerUserID, "owner cleared")

	_, err = stores.Inbox.SetMailboxStatus(ctx, org.ID, model.NewMailboxID(newUUID(t)), model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(8),
	})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Inbox.UpdateMailbox(ctx, org.ID, model.Mailbox{ID: model.NewMailboxID(newUUID(t)), QuotaBytes: model.MinMailboxQuota, UpdatedAt: at(9)})
	require.ErrorIs(t, err, model.ErrNotFound)
	for name, r := range map[string]model.MailboxStatusReport{
		"provisioning":  {Status: model.MailboxProvisioning, ObservedUpdatedAt: at(9)},
		"active reason": {Status: model.MailboxActive, Reason: model.MailboxRejected, ObservedUpdatedAt: at(9)},
		"failed bare":   {Status: model.MailboxFailed, ObservedUpdatedAt: at(9)},
		"no time":       {Status: model.MailboxActive},
	} {
		_, err := stores.Inbox.SetMailboxStatus(ctx, org.ID, mailbox.ID, r)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	for name, mutate := range map[string]func(m *model.Mailbox){
		"quota": func(m *model.Mailbox) { m.QuotaBytes = model.MaxMailboxQuota + 1 },
		"time":  func(m *model.Mailbox) { m.UpdatedAt = time.Time{} },
		"owner": func(m *model.Mailbox) { m.OwnerUserID = "usr_bad" },
	} {
		bad := upd
		mutate(&bad)
		_, err := stores.Inbox.UpdateMailbox(ctx, org.ID, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func inboxMailboxListAndDelete(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	otherDomain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	ids := make([]model.MailboxID, 0, 5)
	for i := range 5 {
		m := newMailbox(t, domain, unique("u"), 10+i)
		require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, m))
		ids = append(ids, m.ID)
	}
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, otherDomain, "other", 20)))
	all := collect(t, 2, func(p model.PageRequest) (model.Page[model.Mailbox], error) {
		return stores.Inbox.ListMailboxes(ctx, org.ID, domain.ID, p)
	})
	require.Len(t, all, 5)
	for i := range all {
		assert.Equal(t, ids[len(ids)-1-i], all[i].ID, "newest first")
	}
	_, err := stores.Inbox.ListMailboxes(ctx, org.ID, domain.ID, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)

	victim := all[0]
	require.ErrorIs(t, stores.Inbox.DeleteMailbox(ctx, org.ID, otherDomain.ID, victim.ID), model.ErrNotFound, "wrong domain")
	require.NoError(t, stores.Inbox.DeleteMailbox(ctx, org.ID, domain.ID, victim.ID))
	require.ErrorIs(t, stores.Inbox.DeleteMailbox(ctx, org.ID, domain.ID, victim.ID), model.ErrNotFound)
	_, err = stores.Inbox.GetMailbox(ctx, org.ID, domain.ID, victim.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	// The address is free again, for a mailbox or an alias.
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, victim.LocalPart, 30)))
}

func inboxAliases(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "ana", 2)))

	require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, "ana", 3)), model.ErrConflict, "taken by a mailbox")
	alias := newAlias(t, domain, "sales", 3)
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org.ID, alias))
	require.ErrorIs(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "sales", 4)), model.ErrConflict, "taken by an alias")
	require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, "sales", 4)), model.ErrConflict)
	catch := newAlias(t, domain, model.CatchAllLocalPart, 5)
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org.ID, catch))
	require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, org.ID, newAlias(t, domain, model.CatchAllLocalPart, 6)), model.ErrConflict, "one catch-all")
	dupID := newAlias(t, domain, "zed", 6)
	dupID.ID = alias.ID
	require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, org.ID, dupID), model.ErrConflict)

	got, err := stores.Inbox.GetAliasByLocalPart(ctx, org.ID, domain.ID, "sales")
	require.NoError(t, err)
	assert.Equal(t, alias.ID, got.ID)
	assert.Equal(t, alias.Targets, got.Targets)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, domain.ID, got.DomainID)
	sameTime(t, at(3), got.CreatedAt)
	got.Targets[0] = "mutated@example.com"
	again, err := stores.Inbox.GetAliasByLocalPart(ctx, org.ID, domain.ID, "sales")
	require.NoError(t, err)
	assert.Equal(t, alias.Targets, again.Targets, "returned values are copies")
	c, err := stores.Inbox.GetAliasByLocalPart(ctx, org.ID, domain.ID, model.CatchAllLocalPart)
	require.NoError(t, err)
	assert.True(t, c.CatchAll())

	list := collect(t, 1, func(p model.PageRequest) (model.Page[model.Alias], error) {
		return stores.Inbox.ListAliases(ctx, org.ID, domain.ID, p)
	})
	require.Len(t, list, 2)
	assert.Equal(t, catch.ID, list[0].ID, "newest first")

	_, err = stores.Inbox.GetAliasByLocalPart(ctx, other.ID, domain.ID, "sales")
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := stores.Inbox.ListAliases(ctx, other.ID, domain.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	require.ErrorIs(t, stores.Inbox.DeleteAlias(ctx, other.ID, domain.ID, alias.ID), model.ErrNotFound)
	foreign := newAlias(t, domain, "eve", 7)
	foreign.OrgID = other.ID
	require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, other.ID, foreign), model.ErrNotFound)
	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return stores.Inbox.CreateAlias(ctx, tenant, newAlias(t, domain, unique("a"), 8))
	})

	require.NoError(t, stores.Inbox.DeleteAlias(ctx, org.ID, domain.ID, alias.ID))
	require.ErrorIs(t, stores.Inbox.DeleteAlias(ctx, org.ID, domain.ID, alias.ID), model.ErrNotFound)
	require.ErrorIs(t, stores.Inbox.DeleteAlias(ctx, org.ID, domain.ID, "als_bad"), model.ErrNotFound)
	_, err = stores.Inbox.GetAliasByLocalPart(ctx, org.ID, domain.ID, "sales")
	require.ErrorIs(t, err, model.ErrNotFound)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, domain, "sales", 9)), "address freed")

	for name, mutate := range map[string]func(a *model.Alias){
		"local":     func(a *model.Alias) { a.LocalPart = "a b" },
		"empty":     func(a *model.Alias) { a.Targets = nil },
		"too many":  func(a *model.Alias) { a.Targets = make([]string, model.MaxAliasTargets+1) },
		"dup":       func(a *model.Alias) { a.Targets = []string{"x@example.com", "x@example.com"} },
		"malformed": func(a *model.Alias) { a.Targets = []string{"not an address"} },
		"created":   func(a *model.Alias) { a.CreatedAt = time.Time{} },
	} {
		bad := newAlias(t, domain, unique("a"), 10)
		mutate(&bad)
		require.ErrorIs(t, stores.Inbox.CreateAlias(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxInboundRoutes(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	otherDomain := storedDNSDomain(ctx, t, stores, org.ID, 1)

	route := newRoute(t, domain, "reply+*", 2)
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, route))
	require.ErrorIs(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, domain, "reply+*", 3)), model.ErrConflict, "pattern taken")
	dupID := newRoute(t, domain, "x", 3)
	dupID.ID = route.ID
	require.ErrorIs(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, dupID), model.ErrConflict)
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, otherDomain, "reply+*", 3)), "same pattern on another domain")
	supportRoute := newRoute(t, domain, "support", 4)
	supportRoute.StripReplies = false
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, supportRoute))

	got, err := stores.Inbox.GetInboundRoute(ctx, org.ID, domain.ID, route.ID)
	require.NoError(t, err)
	assert.Equal(t, route.ID, got.ID)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, domain.ID, got.DomainID)
	assert.Equal(t, "reply+*", got.Pattern)
	assert.Equal(t, route.WebhookURL, got.WebhookURL)
	assert.True(t, got.StripReplies)
	assert.Equal(t, route.SecretSealed, got.SecretSealed)
	sameTime(t, at(2), got.CreatedAt)
	_, err = stores.Inbox.GetInboundRoute(ctx, org.ID, otherDomain.ID, route.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "wrong domain")
	_, err = stores.Inbox.GetInboundRoute(ctx, org.ID, domain.ID, "rte_bad")
	require.ErrorIs(t, err, model.ErrNotFound)

	n, err := stores.Inbox.CountInboundRoutes(ctx, org.ID, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	list := collect(t, 1, func(p model.PageRequest) (model.Page[model.InboundRoute], error) {
		return stores.Inbox.ListInboundRoutes(ctx, org.ID, domain.ID, p)
	})
	require.Len(t, list, 2)
	assert.Equal(t, supportRoute.ID, list[0].ID, "newest first")
	assert.False(t, list[0].StripReplies)

	_, err = stores.Inbox.GetInboundRoute(ctx, other.ID, domain.ID, route.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	n, err = stores.Inbox.CountInboundRoutes(ctx, other.ID, domain.ID)
	require.NoError(t, err)
	assert.Zero(t, n)
	page, err := stores.Inbox.ListInboundRoutes(ctx, other.ID, domain.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	require.ErrorIs(t, stores.Inbox.DeleteInboundRoute(ctx, other.ID, domain.ID, route.ID), model.ErrNotFound)
	foreign := newRoute(t, domain, "eve", 5)
	foreign.OrgID = other.ID
	require.ErrorIs(t, stores.Inbox.CreateInboundRoute(ctx, other.ID, foreign), model.ErrNotFound)
	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return stores.Inbox.CreateInboundRoute(ctx, tenant, newRoute(t, domain, unique("p"), 6))
	})

	require.NoError(t, stores.Inbox.DeleteInboundRoute(ctx, org.ID, domain.ID, route.ID))
	require.ErrorIs(t, stores.Inbox.DeleteInboundRoute(ctx, org.ID, domain.ID, route.ID), model.ErrNotFound)
	require.ErrorIs(t, stores.Inbox.DeleteInboundRoute(ctx, org.ID, domain.ID, "rte_bad"), model.ErrNotFound)
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, domain, "reply+*", 7)), "pattern freed")

	for name, mutate := range map[string]func(r *model.InboundRoute){
		"pattern": func(r *model.InboundRoute) { r.Pattern = "a*b*" },
		"http":    func(r *model.InboundRoute) { r.WebhookURL = "http://hooks.example.com/" },
		"secret":  func(r *model.InboundRoute) { r.SecretSealed = nil },
		"created": func(r *model.InboundRoute) { r.CreatedAt = time.Time{} },
	} {
		bad := newRoute(t, domain, unique("p"), 8)
		mutate(&bad)
		require.ErrorIs(t, stores.Inbox.CreateInboundRoute(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxRacingAddressClaims(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	d := storedDNSDomain(ctx, t, stores, org.ID, 1)
	mailboxes := make([]model.Mailbox, raceCount)
	aliases := make([]model.Alias, raceCount)
	for i := range raceCount {
		mailboxes[i] = newMailbox(t, d, "race", 2)
		aliases[i] = newAlias(t, d, "race", 2)
	}
	errs := race(raceCount, func(i int) error {
		if i%2 == 0 {
			return stores.Inbox.CreateMailbox(ctx, org.ID, mailboxes[i])
		}
		return stores.Inbox.CreateAlias(ctx, org.ID, aliases[i])
	})
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
			continue
		}
		require.ErrorIs(t, err, model.ErrConflict)
	}
	assert.Equal(t, 1, won, "exactly one claim of the address wins")
}

func inboxTenantTransaction(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, tx := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, orgA.ID, 1)
	mailbox := newMailbox(t, domain, "ana", 2)
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, orgA.ID, mailbox))

	err := tx.InTenantTx(ctx, orgB.ID, func(ctx context.Context, txs ports.Stores) error {
		_, err := txs.Inbox.GetMailbox(ctx, orgA.ID, domain.ID, mailbox.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "a call naming another organization")
		require.ErrorIs(t, txs.Inbox.CreateAlias(ctx, orgA.ID, newAlias(t, domain, "x", 3)), model.ErrNotFound)
		_, err = txs.Inbox.GetInboundSettings(ctx, orgA.ID, domain.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		return nil
	})
	require.NoError(t, err)

	boom := errors.New("boom")
	err = tx.InTenantTx(ctx, orgA.ID, func(ctx context.Context, txs ports.Stores) error {
		require.NoError(t, txs.Inbox.DeleteMailbox(ctx, orgA.ID, domain.ID, mailbox.ID))
		require.NoError(t, txs.Inbox.CreateAlias(ctx, orgA.ID, newAlias(t, domain, "ana", 4)))
		require.ErrorIs(t, txs.Inbox.CreateMailbox(ctx, orgA.ID, newMailbox(t, domain, "ana", 4)), model.ErrConflict,
			"a failed write leaves the transaction usable")
		return boom
	})
	require.ErrorIs(t, err, boom)
	got, err := stores.Inbox.GetMailbox(ctx, orgA.ID, domain.ID, mailbox.ID)
	require.NoError(t, err, "the rollback restored the mailbox")
	assert.Equal(t, "ana", got.LocalPart)
	_, err = stores.Inbox.GetAliasByLocalPart(ctx, orgA.ID, domain.ID, "ana")
	require.ErrorIs(t, err, model.ErrNotFound, "the rollback removed the alias")
}

// inboxConcurrentMailboxLimit proves that LockMailboxCreation makes the
// count-then-insert of a mailbox limit safe: with a limit of three and eight
// concurrent creates, exactly three succeed.
func inboxConcurrentMailboxLimit(t *testing.T, newDriver TxFactory) {
	t.Helper()
	stores, tx := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, stores)
	domain := storedDNSDomain(ctx, t, stores, org.ID, 1)
	const limit, attempts = 3, 8
	errLimit := errors.New("limit reached")

	results := make(chan error, attempts)
	var wg sync.WaitGroup
	for i := range attempts {
		mailbox := newMailbox(t, domain, fmt.Sprintf("box%d", i), 2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- tx.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
				if err := tx.Inbox.LockMailboxCreation(ctx, org.ID); err != nil {
					return fmt.Errorf("lock: %w", err)
				}
				count, err := tx.Inbox.CountMailboxes(ctx, org.ID)
				if err != nil {
					return fmt.Errorf("count: %w", err)
				}
				if count >= limit {
					return errLimit
				}
				return tx.Inbox.CreateMailbox(ctx, org.ID, mailbox)
			})
		}()
	}
	wg.Wait()
	close(results)
	created, refused := 0, 0
	for err := range results {
		switch {
		case err == nil:
			created++
		case errors.Is(err, errLimit):
			refused++
		default:
			require.NoError(t, err)
		}
	}
	assert.Equal(t, limit, created)
	assert.Equal(t, attempts-limit, refused)
	total, err := stores.Inbox.CountMailboxes(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, limit, total)
}
