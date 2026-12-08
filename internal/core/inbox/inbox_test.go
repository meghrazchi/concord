package inbox_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/inbox"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/webhook"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var epoch = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

const hookHost = "hooks.acme.example"

type fixture struct {
	t      *testing.T
	mem    *memory.Store
	clock  *clock.Manual
	ids    *idgen.Generator
	svc    *inbox.Service
	orgA   model.OrgID
	orgB   model.OrgID
	adminA model.Principal
	adminB model.Principal
	domA   model.Domain
	domA2  model.Domain
	domB   model.Domain
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	m := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	km, err := keysmemory.New(nil)
	require.NoError(t, err)
	r := static.New()
	r.SetIP(hookHost, netip.MustParseAddr("93.184.216.34"))
	r.SetIP("internal.acme.example", netip.MustParseAddr("10.0.0.5"))
	svc, err := inbox.New(inbox.Deps{
		Inbox: m.Stores().Inbox, Domains: m.Stores().Domains, Tx: m, Idempotency: m.Stores().Idempotency, Keys: km,
		Resolver: r, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
	})
	require.NoError(t, err)
	f := &fixture{t: t, mem: m, clock: clk, ids: ids, svc: svc}
	f.orgA, f.orgB = f.newOrg("acme"), f.newOrg("globex")
	f.adminA = model.Principal{OrgID: f.orgA, CredentialID: "key_a", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	f.adminB = model.Principal{OrgID: f.orgB, CredentialID: "key_b", Kind: model.CredentialLive, Scopes: model.AllScopes()}
	f.domA = f.newDomain(f.orgA, "acme.example", model.DomainActive)
	f.domA2 = f.newDomain(f.orgA, "tickets.acme.example", model.DomainActive)
	f.domB = f.newDomain(f.orgB, "globex.example", model.DomainActive)
	return f
}

func (f *fixture) uuid() model.UUID {
	u, err := f.ids.NewUUID()
	require.NoError(f.t, err)
	return u
}

func (f *fixture) newOrg(slug string) model.OrgID {
	id := model.NewOrgID(f.uuid())
	require.NoError(f.t, f.mem.Stores().Organizations.CreateOrganization(f.t.Context(), model.Organization{
		ID: id, Slug: slug, Name: slug, TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	return id
}

func (f *fixture) newDomain(org model.OrgID, name string, st model.DomainStatus) model.Domain {
	d := model.Domain{ID: model.NewDomainID(f.uuid()), OrgID: org, Name: name, Status: st, CreatedAt: epoch}
	require.NoError(f.t, f.mem.Stores().Domains.CreateDomain(f.t.Context(), org, d))
	return d
}

var keySeq atomic.Int64

func key() string { return "k-" + time.Unix(keySeq.Add(1), 0).UTC().Format("150405") }

func (f *fixture) enable(p model.Principal, d model.Domain) {
	f.t.Helper()
	_, err := f.svc.UpdateSettings(f.t.Context(), p, string(d.ID), true, key())
	require.NoError(f.t, err)
}

func (f *fixture) mailbox(p model.Principal, d model.Domain, local string) inbox.MailboxView {
	f.t.Helper()
	m, err := f.svc.CreateMailbox(f.t.Context(), p, inbox.CreateMailboxInput{DomainID: string(d.ID), LocalPart: local, IdempotencyKey: key()})
	require.NoError(f.t, err)
	return m
}

func reasonOf(err error) reason.Reason {
	var r *model.RejectionError
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := inbox.New(inbox.Deps{})
	require.Error(t, err)
	f := newFixture(t)
	_ = f
	m := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	km, err := keysmemory.New(nil)
	require.NoError(t, err)
	_, err = inbox.New(inbox.Deps{
		Inbox: m.Stores().Inbox, Domains: m.Stores().Domains, Tx: m, Idempotency: m.Stores().Idempotency, Keys: km,
		Resolver: static.New(), IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Shard: "Bad_Shard",
	})
	require.Error(t, err)
}

func TestSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	st, err := f.svc.GetSettings(ctx, f.adminA, string(f.domA.ID))
	require.NoError(t, err)
	assert.False(t, st.Enabled)

	st, err = f.svc.UpdateSettings(ctx, f.adminA, string(f.domA.ID), true, "set-1")
	require.NoError(t, err)
	assert.True(t, st.Enabled)
	assert.Equal(t, model.DefaultShard, st.Shard)

	// Replay returns the same.
	again, err := f.svc.UpdateSettings(ctx, f.adminA, string(f.domA.ID), true, "set-1")
	require.NoError(t, err)
	assert.True(t, again.Enabled)

	st, err = f.svc.UpdateSettings(ctx, f.adminA, string(f.domA.ID), false, "")
	require.NoError(t, err)
	assert.False(t, st.Enabled)
	assert.Equal(t, model.DefaultShard, st.Shard)

	// Pending domains cannot receive.
	pending := f.newDomain(f.orgA, "pending.acme.example", model.DomainPending)
	_, err = f.svc.UpdateSettings(ctx, f.adminA, string(pending.ID), true, "")
	assert.Equal(t, reason.DomainNotVerified, reasonOf(err))

	// Another organization's domain is not found.
	_, err = f.svc.UpdateSettings(ctx, f.adminB, string(f.domA.ID), true, "")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.GetSettings(ctx, f.adminB, string(f.domA.ID))
	require.ErrorIs(t, err, model.ErrNotFound)

	// Scopes and domain binding.
	readOnly := f.adminA
	readOnly.Scopes = []model.Scope{model.ScopeInboxRead}
	_, err = f.svc.UpdateSettings(ctx, readOnly, string(f.domA.ID), true, "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = f.svc.GetSettings(ctx, model.Principal{}, string(f.domA.ID))
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	bound := f.adminA
	bound.DomainID = f.domA2.ID
	_, err = f.svc.GetSettings(ctx, bound, string(f.domA.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.GetSettings(ctx, f.adminA, "dom_bad")
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.UpdateSettings(ctx, f.adminA, string(f.domA.ID), true, "bad key\n")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestMailboxLifecycle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()

	_, err := f.svc.CreateMailbox(ctx, f.adminA, inbox.CreateMailboxInput{DomainID: string(f.domA.ID), LocalPart: "ana"})
	require.ErrorIs(t, err, model.ErrInvalid, "inbound mail must be enabled first")

	f.enable(f.adminA, f.domA)
	m, err := f.svc.CreateMailbox(ctx, f.adminA, inbox.CreateMailboxInput{DomainID: string(f.domA.ID), LocalPart: "Ana.Silva", IdempotencyKey: "mb-1"})
	require.NoError(t, err)
	assert.Equal(t, "ana.silva", m.LocalPart)
	assert.Equal(t, "ana.silva@acme.example", m.Address)
	assert.Equal(t, model.DefaultMailboxQuota, m.QuotaBytes)
	assert.Equal(t, model.MailboxProvisioning, m.Status)
	assert.True(t, m.Active)

	replay, err := f.svc.CreateMailbox(ctx, f.adminA, inbox.CreateMailboxInput{DomainID: string(f.domA.ID), LocalPart: "Ana.Silva", IdempotencyKey: "mb-1"})
	require.NoError(t, err)
	assert.Equal(t, m.ID, replay.ID)

	_, err = f.svc.CreateMailbox(ctx, f.adminA, inbox.CreateMailboxInput{DomainID: string(f.domA.ID), LocalPart: "ana.silva"})
	assert.Equal(t, reason.AlreadyExists, reasonOf(err))

	for _, in := range []inbox.CreateMailboxInput{
		{DomainID: string(f.domA.ID), LocalPart: "bad..dots"},
		{DomainID: string(f.domA.ID), LocalPart: "x", QuotaBytes: 10},
		{DomainID: string(f.domA.ID), LocalPart: "x", OwnerUserID: "nope"},
		{DomainID: string(f.domA.ID), LocalPart: "x", IdempotencyKey: "\x00"},
	} {
		_, err := f.svc.CreateMailbox(ctx, f.adminA, in)
		require.ErrorIs(t, err, model.ErrInvalid)
	}

	got, err := f.svc.GetMailbox(ctx, f.adminA, string(f.domA.ID), string(m.ID))
	require.NoError(t, err)
	assert.Equal(t, m.Address, got.Address)
	_, err = f.svc.GetMailbox(ctx, f.adminB, string(f.domA.ID), string(m.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.GetMailbox(ctx, f.adminA, string(f.domA.ID), "mbx_bad")
	require.ErrorIs(t, err, model.ErrInvalid)

	page, err := f.svc.ListMailboxes(ctx, f.adminA, string(f.domA.ID), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)

	// Update: partial, back to provisioning, strictly newer UpdatedAt.
	f.reportActive(m)
	q := int64(2 << 30)
	off := false
	user := string(model.NewUserID(f.uuid()))
	up, err := f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{
		DomainID: string(f.domA.ID), MailboxID: string(m.ID), QuotaBytes: &q, Active: &off, OwnerUserID: &user,
	})
	require.NoError(t, err)
	assert.Equal(t, q, up.QuotaBytes)
	assert.False(t, up.Active)
	assert.Equal(t, model.UserID(user), up.OwnerUserID)
	assert.Equal(t, model.MailboxProvisioning, up.Status)
	assert.True(t, up.UpdatedAt.After(m.UpdatedAt))

	_, err = f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{DomainID: string(f.domA.ID), MailboxID: string(m.ID)})
	require.ErrorIs(t, err, model.ErrInvalid)
	zero := int64(0)
	_, err = f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{DomainID: string(f.domA.ID), MailboxID: string(m.ID), QuotaBytes: &zero})
	require.ErrorIs(t, err, model.ErrInvalid)

	// Idempotent update replays the current state.
	on := true
	u1, err := f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{DomainID: string(f.domA.ID), MailboxID: string(m.ID), Active: &on, IdempotencyKey: "up-1"})
	require.NoError(t, err)
	u2, err := f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{DomainID: string(f.domA.ID), MailboxID: string(m.ID), Active: &on, IdempotencyKey: "up-1"})
	require.NoError(t, err)
	assert.Equal(t, u1.UpdatedAt, u2.UpdatedAt)

	require.ErrorIs(t, f.svc.DeleteMailbox(ctx, f.adminB, string(f.domA.ID), string(m.ID), ""), model.ErrNotFound)
	require.NoError(t, f.svc.DeleteMailbox(ctx, f.adminA, string(f.domA.ID), string(m.ID), "del-1"))
	require.ErrorIs(t, f.svc.DeleteMailbox(ctx, f.adminA, string(f.domA.ID), string(m.ID), ""), model.ErrNotFound)
	require.ErrorIs(t, f.svc.DeleteMailbox(ctx, f.adminA, string(f.domA.ID), "x", ""), model.ErrInvalid)
	// The address is free again.
	f.mailbox(f.adminA, f.domA, "ana.silva")
}

func (f *fixture) reportActive(m inbox.MailboxView) {
	f.t.Helper()
	ok, err := f.svc.ReportMailboxStatus(f.t.Context(), string(m.OrgID), string(m.ID),
		model.MailboxStatusReport{Status: model.MailboxActive, ObservedUpdatedAt: m.UpdatedAt})
	require.NoError(f.t, err)
	require.True(f.t, ok)
}

func TestAliases(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enable(f.adminA, f.domA)
	f.enable(f.adminA, f.domA2)
	f.enable(f.adminB, f.domB)
	f.mailbox(f.adminA, f.domA, "ana")
	f.mailbox(f.adminA, f.domA2, "support")
	f.mailbox(f.adminB, f.domB, "eve")

	a, err := f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{
		DomainID: string(f.domA.ID), LocalPart: "Sales", Targets: []string{"ANA@acme.example", "support@tickets.acme.example", "ana@acme.example"},
		IdempotencyKey: "al-1",
	})
	require.NoError(t, err)
	assert.Equal(t, "sales@acme.example", a.Address)
	assert.Equal(t, []string{"ana@acme.example", "support@tickets.acme.example"}, a.Targets)
	replay, err := f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{
		DomainID: string(f.domA.ID), LocalPart: "Sales", Targets: []string{"ANA@acme.example", "support@tickets.acme.example", "ana@acme.example"},
		IdempotencyKey: "al-1",
	})
	require.NoError(t, err)
	assert.Equal(t, a.ID, replay.ID)

	catch, err := f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{DomainID: string(f.domA.ID), LocalPart: "*", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)
	assert.Equal(t, "*@acme.example", catch.Address)

	for name, in := range map[string]inbox.CreateAliasInput{
		"address of a mailbox": {LocalPart: "ana", Targets: []string{"support@tickets.acme.example"}},
		"other org target":     {LocalPart: "x", Targets: []string{"eve@globex.example"}},
		"unknown target":       {LocalPart: "x", Targets: []string{"nobody@acme.example"}},
		"bad target":           {LocalPart: "x", Targets: []string{"not an address"}},
		"self":                 {LocalPart: "x", Targets: []string{"x@acme.example"}},
		"no targets":           {LocalPart: "x"},
		"too many":             {LocalPart: "x", Targets: make([]string, 21)},
		"bad local":            {LocalPart: "a b", Targets: []string{"ana@acme.example"}},
		"second catch-all":     {LocalPart: "*", Targets: []string{"ana@acme.example"}},
	} {
		in.DomainID = string(f.domA.ID)
		_, err := f.svc.CreateAlias(ctx, f.adminA, in)
		require.Error(t, err, name)
	}

	page, err := f.svc.ListAliases(ctx, f.adminA, string(f.domA.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2)
	_, err = f.svc.ListAliases(ctx, f.adminB, string(f.domA.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)

	require.ErrorIs(t, f.svc.DeleteAlias(ctx, f.adminB, string(f.domA.ID), string(a.ID), ""), model.ErrNotFound)
	require.NoError(t, f.svc.DeleteAlias(ctx, f.adminA, string(f.domA.ID), string(a.ID), ""))
	require.ErrorIs(t, f.svc.DeleteAlias(ctx, f.adminA, string(f.domA.ID), "als_x", ""), model.ErrInvalid)
}

func TestRoutes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enable(f.adminA, f.domA2)

	c, err := f.svc.CreateRoute(ctx, f.adminA, inbox.CreateRouteInput{
		DomainID: string(f.domA2.ID), Pattern: "Reply+*", WebhookURL: "https://" + hookHost + "/mail", StripReplies: true,
		IdempotencyKey: "rt-1",
	})
	require.NoError(t, err)
	assert.Equal(t, "reply+*", c.Route.Pattern)
	assert.True(t, strings.HasPrefix(c.Secret, webhook.SecretPrefix))
	replay, err := f.svc.CreateRoute(ctx, f.adminA, inbox.CreateRouteInput{
		DomainID: string(f.domA2.ID), Pattern: "Reply+*", WebhookURL: "https://" + hookHost + "/mail", StripReplies: true,
		IdempotencyKey: "rt-1",
	})
	require.NoError(t, err)
	assert.Equal(t, c.Secret, replay.Secret)
	assert.Equal(t, c.Route.ID, replay.Route.ID)

	_, err = f.svc.CreateRoute(ctx, f.adminA, inbox.CreateRouteInput{DomainID: string(f.domA2.ID), Pattern: "reply+*", WebhookURL: "https://" + hookHost + "/other"})
	assert.Equal(t, reason.AlreadyExists, reasonOf(err))
	for name, in := range map[string]inbox.CreateRouteInput{
		"http":       {Pattern: "a", WebhookURL: "http://" + hookHost + "/x"},
		"private":    {Pattern: "a", WebhookURL: "https://internal.acme.example/x"},
		"bad url":    {Pattern: "a", WebhookURL: "::"},
		"two stars":  {Pattern: "a*b*", WebhookURL: "https://" + hookHost + "/x"},
		"bad key":    {Pattern: "a", WebhookURL: "https://" + hookHost + "/x", IdempotencyKey: "\n"},
		"not enable": {Pattern: "a", WebhookURL: "https://" + hookHost + "/x", DomainID: string(f.domA.ID)},
	} {
		if in.DomainID == "" {
			in.DomainID = string(f.domA2.ID)
		}
		_, err := f.svc.CreateRoute(ctx, f.adminA, in)
		require.Error(t, err, name)
	}

	got, err := f.svc.GetRoute(ctx, f.adminA, string(f.domA2.ID), string(c.Route.ID))
	require.NoError(t, err)
	assert.Equal(t, c.Route.WebhookURL, got.WebhookURL)
	_, err = f.svc.GetRoute(ctx, f.adminB, string(f.domA2.ID), string(c.Route.ID))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = f.svc.GetRoute(ctx, f.adminA, string(f.domA2.ID), "rte_x")
	require.ErrorIs(t, err, model.ErrInvalid)
	page, err := f.svc.ListRoutes(ctx, f.adminA, string(f.domA2.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)

	require.NoError(t, f.svc.DeleteRoute(ctx, f.adminA, string(f.domA2.ID), string(c.Route.ID), ""))
	require.ErrorIs(t, f.svc.DeleteRoute(ctx, f.adminA, string(f.domA2.ID), string(c.Route.ID), ""), model.ErrNotFound)
	require.ErrorIs(t, f.svc.DeleteRoute(ctx, f.adminA, string(f.domA2.ID), "x", ""), model.ErrInvalid)
}

func TestRouteLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.enable(f.adminA, f.domA)
	for i := range model.MaxRoutesPerDomain {
		_, err := f.svc.CreateRoute(t.Context(), f.adminA, inbox.CreateRouteInput{
			DomainID: string(f.domA.ID), Pattern: "r" + strings.Repeat("x", i%60) + string(rune('a'+i/60)), WebhookURL: "https://" + hookHost + "/m",
		})
		require.NoError(t, err)
	}
	_, err := f.svc.CreateRoute(t.Context(), f.adminA, inbox.CreateRouteInput{DomainID: string(f.domA.ID), Pattern: "last", WebhookURL: "https://" + hookHost + "/m"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestSync(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enable(f.adminA, f.domA)
	f.enable(f.adminB, f.domB)
	m := f.mailbox(f.adminA, f.domA, "ana")
	_, err := f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{DomainID: string(f.domA.ID), LocalPart: "info", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)

	all, err := f.svc.ListInboundDomains(ctx, "", model.PageRequest{Size: 1})
	require.NoError(t, err)
	require.Len(t, all.Items, 1)
	require.NotEmpty(t, all.NextCursor)
	rest, err := f.svc.ListInboundDomains(ctx, model.DefaultShard, model.PageRequest{Cursor: all.NextCursor, Size: 5000})
	require.NoError(t, err)
	require.Len(t, rest.Items, 1)
	assert.Empty(t, rest.NextCursor)
	_, err = f.svc.ListInboundDomains(ctx, "BAD", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.ListInboundDomains(ctx, "", model.PageRequest{Cursor: "junk"})
	require.ErrorIs(t, err, model.ErrInvalid)

	mbs, err := f.svc.ListDomainMailboxes(ctx, string(f.orgA), string(f.domA.ID), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, mbs.Items, 1)
	assert.Equal(t, "ana@acme.example", mbs.Items[0].Address)
	_, err = f.svc.ListDomainMailboxes(ctx, string(f.orgB), string(f.domA.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound, "the domain must belong to the named organization")
	_, err = f.svc.ListDomainMailboxes(ctx, "org_x", string(f.domA.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.ListDomainMailboxes(ctx, string(f.orgA), "dom_x", model.PageRequest{})
	require.ErrorIs(t, err, model.ErrInvalid)

	als, routes, err := f.svc.ListDomainAliases(ctx, string(f.orgA), string(f.domA.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, als.Items, 1)
	assert.False(t, routes)
	_, _, err = f.svc.ListDomainAliases(ctx, string(f.orgB), string(f.domA.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)

	// Status reports: stale versions are ignored, deleted mailboxes too.
	ok, err := f.svc.ReportMailboxStatus(ctx, string(f.orgA), string(m.ID),
		model.MailboxStatusReport{Status: model.MailboxFailed, Reason: model.MailboxRejected, ObservedUpdatedAt: m.UpdatedAt.Add(-time.Second)})
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = f.svc.ReportMailboxStatus(ctx, string(f.orgA), string(m.ID),
		model.MailboxStatusReport{Status: model.MailboxFailed, Reason: model.MailboxRejected, ObservedUpdatedAt: m.UpdatedAt})
	require.NoError(t, err)
	assert.True(t, ok)
	got, err := f.svc.GetMailbox(ctx, f.adminA, string(f.domA.ID), string(m.ID))
	require.NoError(t, err)
	assert.Equal(t, model.MailboxFailed, got.Status)
	assert.Equal(t, model.MailboxRejected, got.StatusReason)
	_, err = f.svc.ReportMailboxStatus(ctx, string(f.orgA), string(m.ID), model.MailboxStatusReport{Status: model.MailboxProvisioning})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.ReportMailboxStatus(ctx, "x", string(m.ID), model.MailboxStatusReport{})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = f.svc.ReportMailboxStatus(ctx, string(f.orgA), "x", model.MailboxStatusReport{})
	require.ErrorIs(t, err, model.ErrInvalid)
	ok, err = f.svc.ReportMailboxStatus(ctx, string(f.orgB), string(m.ID),
		model.MailboxStatusReport{Status: model.MailboxActive, ObservedUpdatedAt: m.UpdatedAt})
	require.NoError(t, err)
	assert.False(t, ok, "another organization cannot report on the mailbox")
}

func TestResolveRecipient(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.enable(f.adminA, f.domA)
	f.mailbox(f.adminA, f.domA, "ana")
	f.mailbox(f.adminA, f.domA, "reply")
	off := f.mailbox(f.adminA, f.domA, "gone")
	no := false
	_, err := f.svc.UpdateMailbox(ctx, f.adminA, inbox.UpdateMailboxInput{DomainID: string(f.domA.ID), MailboxID: string(off.ID), Active: &no})
	require.NoError(t, err)
	_, err = f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{DomainID: string(f.domA.ID), LocalPart: "info", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)
	wild, err := f.svc.CreateRoute(ctx, f.adminA, inbox.CreateRouteInput{DomainID: string(f.domA.ID), Pattern: "reply+*", WebhookURL: "https://" + hookHost + "/a"})
	require.NoError(t, err)
	exact, err := f.svc.CreateRoute(ctx, f.adminA, inbox.CreateRouteInput{DomainID: string(f.domA.ID), Pattern: "reply+vip", WebhookURL: "https://" + hookHost + "/b", StripReplies: true})
	require.NoError(t, err)
	f.enable(f.adminB, f.domB) // no mailboxes

	cases := []struct {
		addr  string
		kind  inbox.RecipientKind
		route *inbox.CreatedRoute
	}{
		{"ana@acme.example", inbox.RecipientMailbox, nil},
		{"ANA@ACME.EXAMPLE", inbox.RecipientMailbox, nil},
		{"ana+news@acme.example", inbox.RecipientMailbox, nil},
		{"info@acme.example", inbox.RecipientAlias, nil},
		{"info+x@acme.example", inbox.RecipientAlias, nil},
		{"reply@acme.example", inbox.RecipientMailbox, nil},
		{"reply+123@acme.example", inbox.RecipientRoute, &wild},
		{"reply+vip@acme.example", inbox.RecipientRoute, &exact},
		{"gone@acme.example", inbox.RecipientUnknown, nil},
		{"nobody@acme.example", inbox.RecipientUnknown, nil},
		{"ana@globex.example", inbox.RecipientUnknown, nil},
		{"ana@tickets.acme.example", inbox.RecipientUnknown, nil}, // inbound not enabled
		{"ana@unknown.example", inbox.RecipientUnknown, nil},
		{"not-an-address", inbox.RecipientUnknown, nil},
		{"a b@acme.example", inbox.RecipientUnknown, nil},
		{"ana@-bad-", inbox.RecipientUnknown, nil},
		{"", inbox.RecipientUnknown, nil},
		{strings.Repeat("a", 300) + "@acme.example", inbox.RecipientUnknown, nil},
	}
	for _, c := range cases {
		res, err := f.svc.ResolveRecipient(ctx, c.addr)
		require.NoError(t, err, c.addr)
		assert.Equal(t, c.kind, res.Kind, c.addr)
		if c.kind != inbox.RecipientUnknown {
			assert.Equal(t, f.orgA, res.OrgID, c.addr)
			assert.Equal(t, f.domA.ID, res.DomainID, c.addr)
		}
		if c.route != nil {
			require.NotNil(t, res.Route, c.addr)
			assert.Equal(t, c.route.Route.ID, res.Route.ID)
			assert.Equal(t, c.route.Secret, res.Route.Secret)
			assert.Equal(t, c.route.Route.StripReplies, res.Route.StripReplies)
		} else {
			assert.Nil(t, res.Route, c.addr)
		}
	}

	_, err = f.svc.CreateAlias(ctx, f.adminA, inbox.CreateAliasInput{DomainID: string(f.domA.ID), LocalPart: "*", Targets: []string{"ana@acme.example"}})
	require.NoError(t, err)
	res, err := f.svc.ResolveRecipient(ctx, "nobody@acme.example")
	require.NoError(t, err)
	assert.Equal(t, inbox.RecipientAlias, res.Kind, "the catch-all takes unknown addresses")
}

// failingInbox fails every call with ErrUnavailable.
type failingInbox struct{ ports.InboxStore }

func (failingInbox) GetInboundSettings(context.Context, model.OrgID, model.DomainID) (model.InboundSettings, error) {
	return model.InboundSettings{}, model.ErrUnavailable
}

func TestResolveRecipientStoreDown(t *testing.T) {
	t.Parallel()
	m := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	km, err := keysmemory.New(nil)
	require.NoError(t, err)
	org := model.NewOrgID(model.UUID{1})
	require.NoError(t, m.Stores().Organizations.CreateOrganization(t.Context(), model.Organization{
		ID: org, Slug: "o", Name: "o", TrustTier: model.TrustProbation, CreatedAt: epoch,
	}))
	d := model.Domain{ID: model.NewDomainID(model.UUID{2}), OrgID: org, Name: "down.example", Status: model.DomainActive, CreatedAt: epoch}
	require.NoError(t, m.Stores().Domains.CreateDomain(t.Context(), org, d))
	svc, err := inbox.New(inbox.Deps{
		Inbox: failingInbox{m.Stores().Inbox}, Domains: m.Stores().Domains, Tx: m, Idempotency: m.Stores().Idempotency,
		Keys: km, Resolver: static.New(), IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk),
	})
	require.NoError(t, err)
	_, err = svc.ResolveRecipient(t.Context(), "a@down.example")
	require.ErrorIs(t, err, model.ErrUnavailable)
	p := model.Principal{OrgID: org, CredentialID: "key_a", Scopes: model.AllScopes()}
	_, err = svc.GetSettings(t.Context(), p, string(d.ID))
	require.ErrorIs(t, err, model.ErrUnavailable)
}
