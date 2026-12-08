package porttest

import (
	"context"
	"errors"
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
		"MailboxUpdateAndStatus": inboxMailboxUpdateAndStatus,
		"MailboxListAndDelete":   inboxMailboxListAndDelete,
		"Aliases":                inboxAliases,
		"InboundRoutes":          inboxInboundRoutes,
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
	s, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, s), newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)

	_, err := s.Inbox.GetInboundSettings(ctx, org.ID, d.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "never set")

	enable(t, s, d, "default", true)
	got, err := s.Inbox.GetInboundSettings(ctx, org.ID, d.ID)
	require.NoError(t, err)
	assert.True(t, got.Enabled)
	assert.Equal(t, "default", got.Shard)
	assert.Equal(t, d.ID, got.DomainID)
	assert.Equal(t, org.ID, got.OrgID)
	sameTime(t, at(5), got.UpdatedAt)

	require.NoError(t, s.Inbox.PutInboundSettings(ctx, org.ID, model.InboundSettings{
		OrgID: org.ID, DomainID: d.ID, Enabled: false, Shard: "eu-1", UpdatedAt: at(9),
	}))
	got, err = s.Inbox.GetInboundSettings(ctx, org.ID, d.ID)
	require.NoError(t, err)
	assert.False(t, got.Enabled)
	assert.Equal(t, "eu-1", got.Shard)
	sameTime(t, at(9), got.UpdatedAt)

	_, err = s.Inbox.GetInboundSettings(ctx, other.ID, d.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "another organization")
	err = s.Inbox.PutInboundSettings(ctx, other.ID, model.InboundSettings{
		OrgID: other.ID, DomainID: d.ID, Enabled: true, Shard: "default", UpdatedAt: at(9),
	})
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's domain")
	for name, st := range map[string]model.InboundSettings{
		"shard":   {OrgID: org.ID, DomainID: d.ID, Shard: "EU 1", UpdatedAt: at(9)},
		"time":    {OrgID: org.ID, DomainID: d.ID, Shard: "default"},
		"tenant":  {OrgID: other.ID, DomainID: d.ID, Shard: "default", UpdatedAt: at(9)},
		"no dom":  {OrgID: org.ID, Shard: "default", UpdatedAt: at(9)},
		"no org":  {DomainID: d.ID, Shard: "default", UpdatedAt: at(9)},
		"too big": {OrgID: org.ID, DomainID: d.ID, Shard: "a123456789012345678901234567890123", UpdatedAt: at(9)},
	} {
		require.ErrorIs(t, s.Inbox.PutInboundSettings(ctx, org.ID, st), model.ErrInvalid, name)
	}
}

func inboxListInboundDomains(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, tx := newDriver(t)
	ctx := t.Context()
	shard := unique("s")
	orgA, orgB := newOrg(t, s), newOrg(t, s)
	want := make([]model.DomainID, 0, 4)
	for i := range 3 {
		d := storedDNSDomain(ctx, t, s, orgA.ID, i)
		enable(t, s, d, shard, true)
		want = append(want, d.ID)
	}
	db := storedDNSDomain(ctx, t, s, orgB.ID, 4)
	enable(t, s, db, shard, true)
	want = append(want, db.ID)
	off := storedDNSDomain(ctx, t, s, orgB.ID, 5)
	enable(t, s, off, shard, false)
	elsewhere := storedDNSDomain(ctx, t, s, orgB.ID, 6)
	enable(t, s, elsewhere, unique("s"), true)

	all, err := s.Inbox.ListInboundDomains(ctx, shard, "", 1000)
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

	first, err := s.Inbox.ListInboundDomains(ctx, shard, "", 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	rest, err := s.Inbox.ListInboundDomains(ctx, shard, first[1].DomainID, 1000)
	require.NoError(t, err)
	assert.Len(t, rest, 2)
	assert.Equal(t, all[2:], rest)

	none, err := s.Inbox.ListInboundDomains(ctx, unique("s"), "", 10)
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
		_, err := s.Inbox.ListInboundDomains(ctx, args.shard, args.after, args.limit)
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
	s, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, s), newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	owner := model.NewUserID(newUUID(t))

	m := newMailbox(t, d, "ana", 2)
	m.OwnerUserID = owner
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, m))

	got, err := s.Inbox.GetMailbox(ctx, org.ID, d.ID, m.ID)
	require.NoError(t, err)
	assert.Equal(t, m.ID, got.ID)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, d.ID, got.DomainID)
	assert.Equal(t, "ana", got.LocalPart)
	assert.Equal(t, model.DefaultMailboxQuota, got.QuotaBytes)
	assert.Equal(t, owner, got.OwnerUserID)
	assert.True(t, got.Active)
	assert.Equal(t, model.MailboxProvisioning, got.Status)
	assert.Empty(t, got.StatusReason)
	sameTime(t, at(2), got.CreatedAt)
	sameTime(t, at(2), got.UpdatedAt)

	byLP, err := s.Inbox.GetMailboxByLocalPart(ctx, org.ID, d.ID, "ana")
	require.NoError(t, err)
	assert.Equal(t, m.ID, byLP.ID)
	_, err = s.Inbox.GetMailboxByLocalPart(ctx, org.ID, d.ID, "nobody")
	require.ErrorIs(t, err, model.ErrNotFound)

	dup := newMailbox(t, d, "ana", 3)
	require.ErrorIs(t, s.Inbox.CreateMailbox(ctx, org.ID, dup), model.ErrConflict, "address taken")
	again := newMailbox(t, d, "zed", 3)
	again.ID = m.ID
	require.ErrorIs(t, s.Inbox.CreateMailbox(ctx, org.ID, again), model.ErrConflict, "id taken")

	// Another organization sees nothing and cannot create on the domain.
	_, err = s.Inbox.GetMailbox(ctx, other.ID, d.ID, m.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = s.Inbox.GetMailboxByLocalPart(ctx, other.ID, d.ID, "ana")
	require.ErrorIs(t, err, model.ErrNotFound)
	foreign := newMailbox(t, d, "eve", 3)
	foreign.OrgID = other.ID
	require.ErrorIs(t, s.Inbox.CreateMailbox(ctx, other.ID, foreign), model.ErrNotFound)
	page, err := s.Inbox.ListMailboxes(ctx, other.ID, d.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	_, err = s.Inbox.UpdateMailbox(ctx, other.ID, got)
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, s.Inbox.DeleteMailbox(ctx, other.ID, d.ID, m.ID), model.ErrNotFound)
	_, err = s.Inbox.SetMailboxStatus(ctx, other.ID, m.ID, model.MailboxStatusReport{Status: model.MailboxActive, ObservedUpdatedAt: at(2)})
	require.ErrorIs(t, err, model.ErrNotFound)

	// Wrong domain and malformed IDs are not found.
	d2 := storedDNSDomain(ctx, t, s, org.ID, 4)
	_, err = s.Inbox.GetMailbox(ctx, org.ID, d2.ID, m.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = s.Inbox.GetMailbox(ctx, org.ID, d.ID, "mbx_bad")
	require.ErrorIs(t, err, model.ErrNotFound)

	// The same local part on another domain is free.
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d2, "ana", 5)))

	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return s.Inbox.CreateMailbox(ctx, tenant, newMailbox(t, d, unique("u"), 6))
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
		bad := newMailbox(t, d, unique("u"), 7)
		mutate(&bad)
		require.ErrorIs(t, s.Inbox.CreateMailbox(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxMailboxUpdateAndStatus(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	m := newMailbox(t, d, "ana", 2)
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, m))

	applied, err := s.Inbox.SetMailboxStatus(ctx, org.ID, m.ID, model.MailboxStatusReport{
		Status: model.MailboxFailed, Reason: model.MailboxRejected, ObservedUpdatedAt: at(2),
	})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err := s.Inbox.GetMailbox(ctx, org.ID, d.ID, m.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxFailed, got.Status)
	assert.Equal(t, model.MailboxRejected, got.StatusReason)
	sameTime(t, at(2), got.UpdatedAt, "a status report does not move updated_at")

	owner := model.NewUserID(newUUID(t))
	upd := got
	upd.QuotaBytes, upd.Active, upd.OwnerUserID, upd.UpdatedAt = model.MinMailboxQuota, false, owner, at(8)
	upd.LocalPart = "ignored"
	after, err := s.Inbox.UpdateMailbox(ctx, org.ID, upd)
	require.NoError(t, err)
	assert.Equal(t, model.MinMailboxQuota, after.QuotaBytes)
	assert.False(t, after.Active)
	assert.Equal(t, owner, after.OwnerUserID)
	assert.Equal(t, "ana", after.LocalPart)
	assert.Equal(t, model.MailboxProvisioning, after.Status)
	assert.Empty(t, after.StatusReason)
	sameTime(t, at(8), after.UpdatedAt)
	sameTime(t, at(2), after.CreatedAt)

	applied, err = s.Inbox.SetMailboxStatus(ctx, org.ID, m.ID, model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(2),
	})
	require.NoError(t, err)
	assert.False(t, applied, "a report about an older version changes nothing")
	got, err = s.Inbox.GetMailbox(ctx, org.ID, d.ID, m.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxProvisioning, got.Status)

	applied, err = s.Inbox.SetMailboxStatus(ctx, org.ID, m.ID, model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(8),
	})
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = s.Inbox.GetMailbox(ctx, org.ID, d.ID, m.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MailboxActive, got.Status)

	upd.OwnerUserID = ""
	upd.UpdatedAt = at(9)
	after, err = s.Inbox.UpdateMailbox(ctx, org.ID, upd)
	require.NoError(t, err)
	assert.Empty(t, after.OwnerUserID, "owner cleared")

	_, err = s.Inbox.SetMailboxStatus(ctx, org.ID, model.NewMailboxID(newUUID(t)), model.MailboxStatusReport{
		Status: model.MailboxActive, ObservedUpdatedAt: at(8),
	})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = s.Inbox.UpdateMailbox(ctx, org.ID, model.Mailbox{ID: model.NewMailboxID(newUUID(t)), QuotaBytes: model.MinMailboxQuota, UpdatedAt: at(9)})
	require.ErrorIs(t, err, model.ErrNotFound)
	for name, r := range map[string]model.MailboxStatusReport{
		"provisioning":  {Status: model.MailboxProvisioning, ObservedUpdatedAt: at(9)},
		"active reason": {Status: model.MailboxActive, Reason: model.MailboxRejected, ObservedUpdatedAt: at(9)},
		"failed bare":   {Status: model.MailboxFailed, ObservedUpdatedAt: at(9)},
		"no time":       {Status: model.MailboxActive},
	} {
		_, err := s.Inbox.SetMailboxStatus(ctx, org.ID, m.ID, r)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	for name, mutate := range map[string]func(m *model.Mailbox){
		"quota": func(m *model.Mailbox) { m.QuotaBytes = model.MaxMailboxQuota + 1 },
		"time":  func(m *model.Mailbox) { m.UpdatedAt = time.Time{} },
		"owner": func(m *model.Mailbox) { m.OwnerUserID = "usr_bad" },
	} {
		bad := upd
		mutate(&bad)
		_, err := s.Inbox.UpdateMailbox(ctx, org.ID, bad)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func inboxMailboxListAndDelete(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	d2 := storedDNSDomain(ctx, t, s, org.ID, 1)
	ids := make([]model.MailboxID, 0, 5)
	for i := range 5 {
		m := newMailbox(t, d, unique("u"), 10+i)
		require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, m))
		ids = append(ids, m.ID)
	}
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d2, "other", 20)))
	all := collect(t, 2, func(p model.PageRequest) (model.Page[model.Mailbox], error) {
		return s.Inbox.ListMailboxes(ctx, org.ID, d.ID, p)
	})
	require.Len(t, all, 5)
	for i := range all {
		assert.Equal(t, ids[len(ids)-1-i], all[i].ID, "newest first")
	}
	_, err := s.Inbox.ListMailboxes(ctx, org.ID, d.ID, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)

	victim := all[0]
	require.ErrorIs(t, s.Inbox.DeleteMailbox(ctx, org.ID, d2.ID, victim.ID), model.ErrNotFound, "wrong domain")
	require.NoError(t, s.Inbox.DeleteMailbox(ctx, org.ID, d.ID, victim.ID))
	require.ErrorIs(t, s.Inbox.DeleteMailbox(ctx, org.ID, d.ID, victim.ID), model.ErrNotFound)
	_, err = s.Inbox.GetMailbox(ctx, org.ID, d.ID, victim.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	// The address is free again, for a mailbox or an alias.
	require.NoError(t, s.Inbox.CreateAlias(ctx, org.ID, newAlias(t, d, victim.LocalPart, 30)))
}

func inboxAliases(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, s), newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d, "ana", 2)))

	require.ErrorIs(t, s.Inbox.CreateAlias(ctx, org.ID, newAlias(t, d, "ana", 3)), model.ErrConflict, "taken by a mailbox")
	a := newAlias(t, d, "sales", 3)
	require.NoError(t, s.Inbox.CreateAlias(ctx, org.ID, a))
	require.ErrorIs(t, s.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d, "sales", 4)), model.ErrConflict, "taken by an alias")
	require.ErrorIs(t, s.Inbox.CreateAlias(ctx, org.ID, newAlias(t, d, "sales", 4)), model.ErrConflict)
	catch := newAlias(t, d, model.CatchAllLocalPart, 5)
	require.NoError(t, s.Inbox.CreateAlias(ctx, org.ID, catch))
	require.ErrorIs(t, s.Inbox.CreateAlias(ctx, org.ID, newAlias(t, d, model.CatchAllLocalPart, 6)), model.ErrConflict, "one catch-all")
	dupID := newAlias(t, d, "zed", 6)
	dupID.ID = a.ID
	require.ErrorIs(t, s.Inbox.CreateAlias(ctx, org.ID, dupID), model.ErrConflict)

	got, err := s.Inbox.GetAliasByLocalPart(ctx, org.ID, d.ID, "sales")
	require.NoError(t, err)
	assert.Equal(t, a.ID, got.ID)
	assert.Equal(t, a.Targets, got.Targets)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, d.ID, got.DomainID)
	sameTime(t, at(3), got.CreatedAt)
	got.Targets[0] = "mutated@example.com"
	again, err := s.Inbox.GetAliasByLocalPart(ctx, org.ID, d.ID, "sales")
	require.NoError(t, err)
	assert.Equal(t, a.Targets, again.Targets, "returned values are copies")
	c, err := s.Inbox.GetAliasByLocalPart(ctx, org.ID, d.ID, model.CatchAllLocalPart)
	require.NoError(t, err)
	assert.True(t, c.CatchAll())

	list := collect(t, 1, func(p model.PageRequest) (model.Page[model.Alias], error) {
		return s.Inbox.ListAliases(ctx, org.ID, d.ID, p)
	})
	require.Len(t, list, 2)
	assert.Equal(t, catch.ID, list[0].ID, "newest first")

	_, err = s.Inbox.GetAliasByLocalPart(ctx, other.ID, d.ID, "sales")
	require.ErrorIs(t, err, model.ErrNotFound)
	page, err := s.Inbox.ListAliases(ctx, other.ID, d.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	require.ErrorIs(t, s.Inbox.DeleteAlias(ctx, other.ID, d.ID, a.ID), model.ErrNotFound)
	foreign := newAlias(t, d, "eve", 7)
	foreign.OrgID = other.ID
	require.ErrorIs(t, s.Inbox.CreateAlias(ctx, other.ID, foreign), model.ErrNotFound)
	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return s.Inbox.CreateAlias(ctx, tenant, newAlias(t, d, unique("a"), 8))
	})

	require.NoError(t, s.Inbox.DeleteAlias(ctx, org.ID, d.ID, a.ID))
	require.ErrorIs(t, s.Inbox.DeleteAlias(ctx, org.ID, d.ID, a.ID), model.ErrNotFound)
	require.ErrorIs(t, s.Inbox.DeleteAlias(ctx, org.ID, d.ID, "als_bad"), model.ErrNotFound)
	_, err = s.Inbox.GetAliasByLocalPart(ctx, org.ID, d.ID, "sales")
	require.ErrorIs(t, err, model.ErrNotFound)
	require.NoError(t, s.Inbox.CreateMailbox(ctx, org.ID, newMailbox(t, d, "sales", 9)), "address freed")

	for name, mutate := range map[string]func(a *model.Alias){
		"local":     func(a *model.Alias) { a.LocalPart = "a b" },
		"empty":     func(a *model.Alias) { a.Targets = nil },
		"too many":  func(a *model.Alias) { a.Targets = make([]string, model.MaxAliasTargets+1) },
		"dup":       func(a *model.Alias) { a.Targets = []string{"x@example.com", "x@example.com"} },
		"malformed": func(a *model.Alias) { a.Targets = []string{"not an address"} },
		"created":   func(a *model.Alias) { a.CreatedAt = time.Time{} },
	} {
		bad := newAlias(t, d, unique("a"), 10)
		mutate(&bad)
		require.ErrorIs(t, s.Inbox.CreateAlias(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxInboundRoutes(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, _ := newDriver(t)
	ctx := t.Context()
	org, other := newOrg(t, s), newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	d2 := storedDNSDomain(ctx, t, s, org.ID, 1)

	r := newRoute(t, d, "reply+*", 2)
	require.NoError(t, s.Inbox.CreateInboundRoute(ctx, org.ID, r))
	require.ErrorIs(t, s.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, d, "reply+*", 3)), model.ErrConflict, "pattern taken")
	dupID := newRoute(t, d, "x", 3)
	dupID.ID = r.ID
	require.ErrorIs(t, s.Inbox.CreateInboundRoute(ctx, org.ID, dupID), model.ErrConflict)
	require.NoError(t, s.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, d2, "reply+*", 3)), "same pattern on another domain")
	r2 := newRoute(t, d, "support", 4)
	r2.StripReplies = false
	require.NoError(t, s.Inbox.CreateInboundRoute(ctx, org.ID, r2))

	got, err := s.Inbox.GetInboundRoute(ctx, org.ID, d.ID, r.ID)
	require.NoError(t, err)
	assert.Equal(t, r.ID, got.ID)
	assert.Equal(t, org.ID, got.OrgID)
	assert.Equal(t, d.ID, got.DomainID)
	assert.Equal(t, "reply+*", got.Pattern)
	assert.Equal(t, r.WebhookURL, got.WebhookURL)
	assert.True(t, got.StripReplies)
	assert.Equal(t, r.SecretSealed, got.SecretSealed)
	sameTime(t, at(2), got.CreatedAt)
	_, err = s.Inbox.GetInboundRoute(ctx, org.ID, d2.ID, r.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "wrong domain")
	_, err = s.Inbox.GetInboundRoute(ctx, org.ID, d.ID, "rte_bad")
	require.ErrorIs(t, err, model.ErrNotFound)

	n, err := s.Inbox.CountInboundRoutes(ctx, org.ID, d.ID)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	list := collect(t, 1, func(p model.PageRequest) (model.Page[model.InboundRoute], error) {
		return s.Inbox.ListInboundRoutes(ctx, org.ID, d.ID, p)
	})
	require.Len(t, list, 2)
	assert.Equal(t, r2.ID, list[0].ID, "newest first")
	assert.False(t, list[0].StripReplies)

	_, err = s.Inbox.GetInboundRoute(ctx, other.ID, d.ID, r.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	n, err = s.Inbox.CountInboundRoutes(ctx, other.ID, d.ID)
	require.NoError(t, err)
	assert.Zero(t, n)
	page, err := s.Inbox.ListInboundRoutes(ctx, other.ID, d.ID, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
	require.ErrorIs(t, s.Inbox.DeleteInboundRoute(ctx, other.ID, d.ID, r.ID), model.ErrNotFound)
	foreign := newRoute(t, d, "eve", 5)
	foreign.OrgID = other.ID
	require.ErrorIs(t, s.Inbox.CreateInboundRoute(ctx, other.ID, foreign), model.ErrNotFound)
	checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
		return s.Inbox.CreateInboundRoute(ctx, tenant, newRoute(t, d, unique("p"), 6))
	})

	require.NoError(t, s.Inbox.DeleteInboundRoute(ctx, org.ID, d.ID, r.ID))
	require.ErrorIs(t, s.Inbox.DeleteInboundRoute(ctx, org.ID, d.ID, r.ID), model.ErrNotFound)
	require.ErrorIs(t, s.Inbox.DeleteInboundRoute(ctx, org.ID, d.ID, "rte_bad"), model.ErrNotFound)
	require.NoError(t, s.Inbox.CreateInboundRoute(ctx, org.ID, newRoute(t, d, "reply+*", 7)), "pattern freed")

	for name, mutate := range map[string]func(r *model.InboundRoute){
		"pattern": func(r *model.InboundRoute) { r.Pattern = "a*b*" },
		"http":    func(r *model.InboundRoute) { r.WebhookURL = "http://hooks.example.com/" },
		"secret":  func(r *model.InboundRoute) { r.SecretSealed = nil },
		"created": func(r *model.InboundRoute) { r.CreatedAt = time.Time{} },
	} {
		bad := newRoute(t, d, unique("p"), 8)
		mutate(&bad)
		require.ErrorIs(t, s.Inbox.CreateInboundRoute(ctx, org.ID, bad), model.ErrInvalid, name)
	}
}

func inboxRacingAddressClaims(t *testing.T, newDriver TxFactory) {
	t.Helper()
	s, _ := newDriver(t)
	ctx := t.Context()
	org := newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, org.ID, 1)
	mailboxes := make([]model.Mailbox, raceCount)
	aliases := make([]model.Alias, raceCount)
	for i := range raceCount {
		mailboxes[i] = newMailbox(t, d, "race", 2)
		aliases[i] = newAlias(t, d, "race", 2)
	}
	errs := race(raceCount, func(i int) error {
		if i%2 == 0 {
			return s.Inbox.CreateMailbox(ctx, org.ID, mailboxes[i])
		}
		return s.Inbox.CreateAlias(ctx, org.ID, aliases[i])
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
	s, tx := newDriver(t)
	ctx := t.Context()
	orgA, orgB := newOrg(t, s), newOrg(t, s)
	d := storedDNSDomain(ctx, t, s, orgA.ID, 1)
	m := newMailbox(t, d, "ana", 2)
	require.NoError(t, s.Inbox.CreateMailbox(ctx, orgA.ID, m))

	err := tx.InTenantTx(ctx, orgB.ID, func(ctx context.Context, txs ports.Stores) error {
		_, err := txs.Inbox.GetMailbox(ctx, orgA.ID, d.ID, m.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "a call naming another organization")
		require.ErrorIs(t, txs.Inbox.CreateAlias(ctx, orgA.ID, newAlias(t, d, "x", 3)), model.ErrNotFound)
		_, err = txs.Inbox.GetInboundSettings(ctx, orgA.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		return nil
	})
	require.NoError(t, err)

	boom := errors.New("boom")
	err = tx.InTenantTx(ctx, orgA.ID, func(ctx context.Context, txs ports.Stores) error {
		require.NoError(t, txs.Inbox.DeleteMailbox(ctx, orgA.ID, d.ID, m.ID))
		require.NoError(t, txs.Inbox.CreateAlias(ctx, orgA.ID, newAlias(t, d, "ana", 4)))
		require.ErrorIs(t, txs.Inbox.CreateMailbox(ctx, orgA.ID, newMailbox(t, d, "ana", 4)), model.ErrConflict,
			"a failed write leaves the transaction usable")
		return boom
	})
	require.ErrorIs(t, err, boom)
	got, err := s.Inbox.GetMailbox(ctx, orgA.ID, d.ID, m.ID)
	require.NoError(t, err, "the rollback restored the mailbox")
	assert.Equal(t, "ana", got.LocalPart)
	_, err = s.Inbox.GetAliasByLocalPart(ctx, orgA.ID, d.ID, "ana")
	require.ErrorIs(t, err, model.ErrNotFound, "the rollback removed the alias")
}
