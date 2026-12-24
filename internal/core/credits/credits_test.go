package credits_test

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var epoch = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

const testPlans = `
version: 1
default_plan: free
restricted_plan: restricted
plans:
  free: {daily_sends: 100, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 10, max_body_retention_days: 30}
  restricted: {daily_sends: 5, mailboxes: 1, storage_bytes: 1048576, mcp_hourly_budget: 1, max_body_retention_days: 30}
`

var (
	adminStaff   = settings.Staff{ID: "staff_ada", Role: settings.StaffAdmin}
	supportStaff = settings.Staff{ID: "staff_sue", Role: settings.StaffSupport}
)

type fixture struct {
	store    *memory.Store
	clock    *clock.Manual
	settings *settings.Service
	svc      *credits.Service
	orgA     model.Organization
	orgB     model.Organization
	reader   *sdkmetric.ManualReader
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	clk := clock.NewManual(epoch)
	store := memory.New()
	ids := idgen.New(clk)
	plans, err := plan.Parse([]byte(testPlans))
	require.NoError(t, err)
	recorder := audit.NewRecorder(ids, clk)
	catalog, err := settings.New(settings.Deps{Settings: store, Orgs: store, Tx: store, Audit: recorder, Clock: clk, Plans: plans})
	require.NoError(t, err)
	reader := sdkmetric.NewManualReader()
	svc, err := credits.New(credits.Deps{
		Tx: store, Credits: store, Orgs: store, Settings: catalog, Audit: recorder, IDs: ids, Clock: clk,
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	}, credits.Config{})
	require.NoError(t, err)
	fix := &fixture{store: store, clock: clk, settings: catalog, svc: svc, reader: reader}
	fix.orgA, fix.orgB = fix.newOrg(t, "acme"), fix.newOrg(t, "other")
	return fix
}

func (fix *fixture) newOrg(t *testing.T, slug string) model.Organization {
	t.Helper()
	u, err := model.NewUUIDv7(epoch, rand.Reader)
	require.NoError(t, err)
	org := model.Organization{
		ID: model.NewOrgID(u), Slug: slug, Name: "Org " + slug, TrustTier: model.TrustVerified, Plan: "free",
		DailySendQuota: 2000, CreatedAt: epoch.Add(-30 * day),
	}
	require.NoError(t, fix.store.Stores().Organizations.CreateOrganization(t.Context(), org))
	return org
}

func readerOf(org model.Organization, scopes ...model.Scope) model.Principal {
	return model.Principal{OrgID: org.ID, Kind: model.CredentialLive, CredentialID: "key_x", Scopes: scopes}
}

func grant(org model.Organization, amount int64, key string) credits.GrantInput {
	return credits.GrantInput{OrgID: org.ID, Amount: amount, Reason: "Goodwill after an outage", Ticket: "SUP-1", IdempotencyKey: key}
}

func (fix *fixture) auditOf(t *testing.T, org model.Organization) []model.AuditEvent {
	t.Helper()
	page, err := fix.store.Stores().Audit.ListAudit(t.Context(), org.ID, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return page.Items
}

func (fix *fixture) balanceOf(t *testing.T, org model.Organization) int64 {
	t.Helper()
	overview, err := fix.svc.Get(t.Context(), readerOf(org, model.ScopeCreditsRead))
	require.NoError(t, err)
	return overview.Balance
}

func rejectionReason(t *testing.T, err error) reason.Reason {
	t.Helper()
	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	return rejection.Reason
}

func TestGrant_addsAGiftAndAuditsItWithTheStaffActor(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	in := grant(fix.orgA, 2500, "grant-1")
	in.ExpiresAt = epoch.Add(30 * day)
	entry, created, err := fix.svc.Grant(t.Context(), adminStaff, in)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, model.CreditGift, entry.Kind)
	assert.Equal(t, int64(2500), entry.BalanceAfter)
	assert.Equal(t, "staff_ada", entry.Actor)
	assert.Equal(t, model.CreditActorStaff, entry.ActorType)
	assert.Equal(t, "SUP-1", entry.Ticket)
	assert.Equal(t, int64(2500), fix.balanceOf(t, fix.orgA))

	events := fix.auditOf(t, fix.orgA)
	require.Len(t, events, 1)
	assert.Equal(t, credits.ActionGrant, events[0].Action)
	assert.Equal(t, model.ActorStaff, events[0].ActorType, "the organization sees a staff action with the staff actor type")
	assert.Equal(t, "staff_ada", events[0].ActorID)
	assert.Equal(t, model.CreditAuditRequestID(entry.ID), events[0].RequestID, "the audit row names the entry")
	assert.Empty(t, fix.auditOf(t, fix.orgB), "another organization sees nothing")

	check, err := fix.svc.CheckLedgers(t.Context())
	require.NoError(t, err)
	assert.True(t, check.Healthy(), "the entry has its audit row")
}

func TestGrant_aRepeatedKeyAddsAndAuditsNothing(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	first, created, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 700, "same-key"))
	require.NoError(t, err)
	require.True(t, created)
	again, created, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 700, "same-key"))
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, int64(700), fix.balanceOf(t, fix.orgA))
	assert.Len(t, fix.auditOf(t, fix.orgA), 1)

	_, _, err = fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 800, "same-key"))
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "the key was used for another amount")
}

func TestGrant_onlyTheAdminRoleWrites(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	for _, role := range []settings.StaffRole{settings.StaffSupport, settings.StaffAbuse, settings.StaffSRE, "intern", ""} {
		staff := settings.Staff{ID: "staff_x", Role: role}
		_, _, err := fix.svc.Grant(t.Context(), staff, grant(fix.orgA, 100, "k-"+string(role)))
		require.ErrorIs(t, err, model.ErrPermissionDenied, "grant as %q", role)
		_, _, err = fix.svc.Reverse(t.Context(), staff, credits.ReverseInput{
			OrgID: fix.orgA.ID, EntryID: model.NewCreditEntryID(model.UUID{1}), Reason: "Mistake", Ticket: "SUP-2", IdempotencyKey: "r-" + string(role),
		})
		require.ErrorIs(t, err, model.ErrPermissionDenied, "reverse as %q", role)
	}
	_, _, err := fix.svc.Grant(t.Context(), settings.Staff{ID: "bad id!", Role: settings.StaffAdmin}, grant(fix.orgA, 100, "k"))
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Zero(t, fix.balanceOf(t, fix.orgA))
	assert.Empty(t, fix.auditOf(t, fix.orgA))
}

func TestGrant_refusesWhatTheCatalogAndTheRulesRefuse(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	limit := int64(settings.DefaultMaxGiftCreditPerGrant)

	_, _, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, limit+1, "too-large"))
	assert.Equal(t, reason.CreditGrantTooLarge, rejectionReason(t, err))
	_, created, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, limit, "at-limit"))
	require.NoError(t, err)
	assert.True(t, created, "the limit itself is allowed")

	_, err = fix.settings.SetPlatform(t.Context(), adminStaff, settings.KeyMaxGiftCreditPerGrant, int64(100))
	require.NoError(t, err)
	_, _, err = fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 101, "lowered"))
	assert.Equal(t, reason.CreditGrantTooLarge, rejectionReason(t, err), "the platform value moves the cap")

	for name, mutate := range map[string]func(*credits.GrantInput){
		"zero amount":          func(in *credits.GrantInput) { in.Amount = 0 },
		"negative amount":      func(in *credits.GrantInput) { in.Amount = -5 },
		"no reason":            func(in *credits.GrantInput) { in.Reason = "" },
		"reason with an email": func(in *credits.GrantInput) { in.Reason = "Refund for jane@example.org" },
		"no ticket":            func(in *credits.GrantInput) { in.Ticket = "" },
		"no key":               func(in *credits.GrantInput) { in.IdempotencyKey = "" },
		"expiry in the past":   func(in *credits.GrantInput) { in.ExpiresAt = epoch.Add(-time.Hour) },
		"expiry too far ahead": func(in *credits.GrantInput) { in.ExpiresAt = epoch.Add(10 * 366 * day) },
	} {
		in := grant(fix.orgA, 50, "invalid")
		mutate(&in)
		_, _, err := fix.svc.Grant(t.Context(), adminStaff, in)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	unknown := grant(fix.orgA, 50, "unknown-org")
	unknown.OrgID = model.NewOrgID(model.UUID{9})
	_, _, err = fix.svc.Grant(t.Context(), adminStaff, unknown)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Equal(t, limit, fix.balanceOf(t, fix.orgA), "only the grant at the limit went through")
}

func TestReverse_restoresTheBalanceAndRefusesASecondTime(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	gift, _, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 900, "g"))
	require.NoError(t, err)
	reverse := credits.ReverseInput{OrgID: fix.orgA.ID, EntryID: gift.ID, Reason: "Granted twice by mistake", Ticket: "SUP-9", IdempotencyKey: "rev-1"}

	reversal, created, err := fix.svc.Reverse(t.Context(), adminStaff, reverse)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, int64(-900), reversal.Amount)
	assert.Equal(t, gift.ID, reversal.Reverses)
	assert.Zero(t, fix.balanceOf(t, fix.orgA))

	original, err := fix.store.Stores().Credits.GetCreditEntry(t.Context(), fix.orgA.ID, gift.ID)
	require.NoError(t, err)
	assert.Equal(t, gift, original, "the original entry is untouched")

	events := fix.auditOf(t, fix.orgA)
	require.Len(t, events, 2)
	actions := []string{events[0].Action, events[1].Action}
	assert.ElementsMatch(t, []string{credits.ActionGrant, credits.ActionReverse}, actions)

	again, created, err := fix.svc.Reverse(t.Context(), adminStaff, reverse)
	require.NoError(t, err)
	assert.False(t, created, "the same key returns the first reversal")
	assert.Equal(t, reversal.ID, again.ID)

	reverse.IdempotencyKey = "rev-2"
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, reverse)
	assert.Equal(t, reason.CreditEntryNotReversible, rejectionReason(t, err), "a second reversal of the same entry")
	reverse.EntryID = reversal.ID
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, reverse)
	assert.Equal(t, reason.CreditEntryNotReversible, rejectionReason(t, err), "a reversal of a reversal")

	reverse.EntryID = model.NewCreditEntryID(model.UUID{7})
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, reverse)
	require.ErrorIs(t, err, model.ErrNotFound)
	reverse.EntryID = "gift_1"
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, reverse)
	require.ErrorIs(t, err, model.ErrInvalid)
	reverse.EntryID = model.NewCreditEntryID(model.UUID{7})
	reverse.OrgID = model.NewOrgID(model.UUID{9})
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, reverse)
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Len(t, fix.auditOf(t, fix.orgA), 2, "refusals audit nothing")
}

func TestReads_requireTheScopeAndStayInsideTheTenant(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, _, err := fix.svc.Grant(t.Context(), adminStaff, credits.GrantInput{
		OrgID: fix.orgA.ID, Amount: 400, Reason: "Welcome", Ticket: "SUP-3", IdempotencyKey: "a", ExpiresAt: epoch.Add(10 * day),
	})
	require.NoError(t, err)
	_, _, err = fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgB, 60, "b"))
	require.NoError(t, err)

	reader := readerOf(fix.orgA, model.ScopeCreditsRead)
	overview, err := fix.svc.Get(t.Context(), reader)
	require.NoError(t, err)
	assert.Equal(t, int64(400), overview.Balance)
	assert.Equal(t, "usd", overview.Currency)
	assert.Equal(t, epoch.Add(10*day), overview.NextExpiry.At)
	assert.Equal(t, int64(400), overview.NextExpiry.Amount)

	page, err := fix.svc.List(t.Context(), reader, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, fix.orgA.ID, page.Items[0].OrgID)
	other, err := fix.svc.List(t.Context(), readerOf(fix.orgB, model.ScopeCreditsRead), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, other.Items, 1)
	assert.Equal(t, int64(60), other.Items[0].Amount, "each organization reads its own ledger")

	noScope := readerOf(fix.orgA, model.ScopeSettingsRead, model.ScopeBillingWrite)
	_, err = fix.svc.Get(t.Context(), noScope)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.List(t.Context(), noScope, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fix.svc.Get(t.Context(), model.Principal{Scopes: []model.Scope{model.ScopeCreditsRead}})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fix.svc.List(t.Context(), reader, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestStaffLedger_everyStaffRoleReads(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, _, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 300, "g"))
	require.NoError(t, err)
	for _, role := range []settings.StaffRole{settings.StaffAdmin, settings.StaffSupport, settings.StaffAbuse, settings.StaffSRE} {
		overview, page, err := fix.svc.StaffLedger(t.Context(), settings.Staff{ID: "staff_r", Role: role}, fix.orgA.ID, model.PageRequest{})
		require.NoError(t, err, role)
		assert.Equal(t, int64(300), overview.Balance)
		assert.Len(t, page.Items, 1)
	}
	_, _, err = fix.svc.StaffLedger(t.Context(), settings.Staff{ID: "staff_r", Role: "intern"}, fix.orgA.ID, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, _, err = fix.svc.StaffLedger(t.Context(), supportStaff, model.NewOrgID(model.UUID{9}), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, _, err = fix.svc.StaffLedger(t.Context(), supportStaff, fix.orgA.ID, model.PageRequest{Cursor: "!"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func purchase(org model.Organization, paymentID string, amount int64) credits.PurchaseInput {
	return credits.PurchaseInput{OrgID: org.ID, Provider: "stripe", PaymentID: paymentID, Amount: amount, Currency: "usd"}
}

func TestPurchase_isRecordedOnceAndReversedByARefund(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	outcome, err := fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_1", 5000))
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeRecorded, outcome)
	assert.Equal(t, int64(5000), fix.balanceOf(t, fix.orgA))

	outcome, err = fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_1", 5000))
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeDuplicate, outcome, "the same payment credits once")
	assert.Equal(t, int64(5000), fix.balanceOf(t, fix.orgA))

	outcome, err = fix.svc.ReversePurchase(t.Context(), fix.orgA.ID, "stripe", "pi_1")
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeRecorded, outcome)
	assert.Zero(t, fix.balanceOf(t, fix.orgA))
	outcome, err = fix.svc.ReversePurchase(t.Context(), fix.orgA.ID, "stripe", "pi_1")
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeDuplicate, outcome, "the dispute of a refunded payment reverses nothing more")
	assert.Zero(t, fix.balanceOf(t, fix.orgA))

	ledger, err := fix.svc.List(t.Context(), readerOf(fix.orgA, model.ScopeCreditsRead), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, ledger.Items, 2)
	assert.Equal(t, model.CreditReversal, ledger.Items[0].Kind)
	assert.Equal(t, model.CreditActorStripe, ledger.Items[0].ActorType)
	assert.Equal(t, model.CreditPurchase, ledger.Items[1].Kind)
	assert.Equal(t, int64(5000), ledger.Items[1].Amount, "the purchase row is unchanged")

	events := fix.auditOf(t, fix.orgA)
	actions := make([]string, 0, len(events))
	for _, event := range events {
		actions = append(actions, event.Action)
		assert.Equal(t, model.ActorSystem, event.ActorType)
	}
	assert.ElementsMatch(t, []string{credits.ActionPurchase, credits.ActionPurchaseReversed}, actions)
}

func TestPurchase_edgeCases(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)

	outcome, err := fix.svc.ReversePurchase(t.Context(), fix.orgA.ID, "stripe", "pi_never_credited")
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeUnknownPurchase, outcome, "a refund of a payment that bought nothing here changes nothing")

	_, err = fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_usd", 100))
	require.NoError(t, err)
	euro := purchase(fix.orgA, "pi_eur", 100)
	euro.Currency = "eur"
	outcome, err = fix.svc.RecordPurchase(t.Context(), euro)
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeCurrencyMismatch, outcome, "a ledger counts in one currency")
	assert.Equal(t, int64(100), fix.balanceOf(t, fix.orgA))

	for name, in := range map[string]credits.PurchaseInput{
		"no payment":     {OrgID: fix.orgA.ID, Provider: "stripe", Amount: 5, Currency: "usd"},
		"no provider":    {OrgID: fix.orgA.ID, PaymentID: "pi_x", Amount: 5, Currency: "usd"},
		"zero amount":    purchase(fix.orgA, "pi_zero", 0),
		"negative":       purchase(fix.orgA, "pi_neg", -5),
		"bad currency":   {OrgID: fix.orgA.ID, Provider: "stripe", PaymentID: "pi_c", Amount: 5, Currency: "US"},
		"unknown org":    purchase(model.Organization{ID: model.NewOrgID(model.UUID{9})}, "pi_o", 5),
		"payment id gap": purchase(fix.orgA, "pi with space", 5),
	} {
		_, err := fix.svc.RecordPurchase(t.Context(), in)
		require.Error(t, err, name)
	}
	_, err = fix.svc.ReversePurchase(t.Context(), fix.orgA.ID, "stripe", "")
	require.ErrorIs(t, err, model.ErrInvalid)

	// A purchase that staff reversed first is not reversed again by the refund.
	_, err = fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_staff", 300))
	require.NoError(t, err)
	entry, err := fix.store.Stores().Credits.GetCreditEntryByKey(t.Context(), fix.orgA.ID, model.CreditPurchaseKey("stripe", "pi_staff"))
	require.NoError(t, err)
	_, _, err = fix.svc.Reverse(t.Context(), adminStaff, credits.ReverseInput{
		OrgID: fix.orgA.ID, EntryID: entry.ID, Reason: "Charged by mistake", Ticket: "SUP-4", IdempotencyKey: "staff-reversal",
	})
	require.NoError(t, err)
	outcome, err = fix.svc.ReversePurchase(t.Context(), fix.orgA.ID, "stripe", "pi_staff")
	require.NoError(t, err)
	assert.Equal(t, credits.OutcomeAlreadyReversed, outcome)
	assert.Equal(t, int64(100), fix.balanceOf(t, fix.orgA))
}

func TestExpireDue_usesTheInjectedClockAndExpiresOnce(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	soon, later := grant(fix.orgA, 500, "soon"), grant(fix.orgB, 300, "later")
	soon.ExpiresAt, later.ExpiresAt = epoch.Add(2*day), epoch.Add(9*day)
	_, _, err := fix.svc.Grant(t.Context(), adminStaff, soon)
	require.NoError(t, err)
	_, _, err = fix.svc.Grant(t.Context(), adminStaff, later)
	require.NoError(t, err)
	_, err = fix.svc.RecordPurchase(t.Context(), purchase(fix.orgA, "pi_a", 1000))
	require.NoError(t, err)

	result, err := fix.svc.ExpireDue(t.Context())
	require.NoError(t, err)
	assert.Zero(t, result.Expired, "nothing is due yet")

	fix.clock.Advance(3 * day)
	result, err = fix.svc.ExpireDue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Expired)
	assert.Equal(t, int64(1000), fix.balanceOf(t, fix.orgA), "the gift is gone, the purchase stays")
	assert.Equal(t, int64(300), fix.balanceOf(t, fix.orgB), "another organization's later gift is untouched")

	result, err = fix.svc.ExpireDue(t.Context())
	require.NoError(t, err)
	assert.Zero(t, result.Expired, "a gift expires once")

	fix.clock.Advance(10 * day)
	result, err = fix.svc.ExpireDue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, result.Expired)
	assert.Zero(t, fix.balanceOf(t, fix.orgB))

	actions := map[string]int{}
	for _, event := range fix.auditOf(t, fix.orgA) {
		actions[event.Action]++
	}
	assert.Equal(t, 1, actions[credits.ActionExpire], "the organization sees the expiry in its audit log")
}

func TestCheckLedgers_flagsAStaffEntryWithoutAnAuditRowAndSetsTheGauges(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	_, _, err := fix.svc.Grant(t.Context(), adminStaff, grant(fix.orgA, 100, "audited"))
	require.NoError(t, err)

	result, err := fix.svc.CheckLedgers(t.Context())
	require.NoError(t, err)
	assert.True(t, result.Healthy())
	assert.EqualValues(t, 1, result.Ledgers)

	// A gift written around the service, without its audit row.
	_, _, err = fix.store.Stores().Credits.AppendCreditEntry(t.Context(), fix.orgB.ID, model.CreditEntry{
		ID: model.NewCreditEntryID(model.UUID{5}), Kind: model.CreditGift, Amount: 10, ActorType: model.CreditActorStaff, Actor: "staff_x",
		Reason: "Direct insert", Ticket: "SUP-5", IdempotencyKey: "direct", CreatedAt: epoch,
	})
	require.NoError(t, err)
	result, err = fix.svc.CheckLedgers(t.Context())
	require.NoError(t, err)
	assert.False(t, result.Healthy())
	assert.EqualValues(t, 1, result.MissingAudit)
	assert.Zero(t, result.Mismatched)

	values := collect(t, fix.reader)
	assert.EqualValues(t, 1, values["concord_credit_staff_entries_without_audit"])
	assert.EqualValues(t, 2, values["concord_credit_ledgers"])
	assert.Equal(t, epoch.Unix(), values["concord_credit_check_last_success_timestamp_seconds"])
	assert.EqualValues(t, 2, values["concord_credit_checks_total"])
	assert.EqualValues(t, 1, values["concord_credit_grants_total"])
}

func collect(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	values := map[string]int64{}
	for _, scope := range data.ScopeMetrics {
		for _, recorded := range scope.Metrics {
			switch d := recorded.Data.(type) {
			case metricdata.Sum[int64]:
				for _, point := range d.DataPoints {
					values[recorded.Name] += point.Value
					for _, kv := range point.Attributes.ToSlice() {
						assert.Contains(t, []string{"source", "outcome", "job", "result"}, string(kv.Key), "%s has a label that could identify a tenant", recorded.Name)
					}
				}
			case metricdata.Gauge[int64]:
				for _, point := range d.DataPoints {
					values[recorded.Name] += point.Value
				}
			}
		}
	}
	return values
}

func TestNew_validatesItsInputs(t *testing.T) {
	t.Parallel()
	_, err := credits.New(credits.Deps{}, credits.Config{})
	require.Error(t, err)
	fix := newFixture(t)
	_, err = credits.New(credits.Deps{
		Tx: fix.store, Credits: fix.store, Orgs: fix.store, Settings: fix.settings, Audit: audit.NewRecorder(idgen.New(fix.clock), fix.clock),
		IDs: idgen.New(fix.clock), Clock: fix.clock,
	}, credits.Config{Interval: time.Second})
	require.ErrorIs(t, err, model.ErrInvalid, "an interval under a minute")
	assert.Equal(t, credits.DefaultInterval, fix.svc.Config().Interval)
}

func TestRun_expiresAndChecksOnStartAndStopsWithItsContext(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	in := grant(fix.orgA, 40, "short")
	in.ExpiresAt = epoch.Add(time.Hour)
	_, _, err := fix.svc.Grant(t.Context(), adminStaff, in)
	require.NoError(t, err)
	fix.clock.Advance(2 * time.Hour)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- fix.svc.Run(ctx) }()
	require.Eventually(t, func() bool { return fix.balanceOf(t, fix.orgA) == 0 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	assert.EqualValues(t, 1, collect(t, fix.reader)["concord_credit_expiries_total"])
}
