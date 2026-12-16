package porttest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newClaim(t *testing.T, orgID model.OrgID, name string, n int) model.DomainClaim {
	t.Helper()
	return model.DomainClaim{
		ID: model.NewDomainID(newUUID(t)), OrgID: orgID, Name: name, Token: unique("claimtoken0000"),
		CreatedAt: at(n), ExpiresAt: at(n + 100),
	}
}

func newDispute(t *testing.T, orgID model.OrgID, name string, n int) model.DomainDispute {
	t.Helper()
	return model.DomainDispute{
		ID: model.NewDisputeID(newUUID(t)), OrgID: orgID, Name: name, Contact: "dns admin, +1 555 0100",
		Token: unique("disputetoken00"), CreatedAt: at(n),
	}
}

// RunDomainClaimStoreSuite runs the claim, ownership and release parts of
// the ports.DomainStore contract and the ports.DomainDisputeStore contract.
func RunDomainClaimStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	t.Run("Claims", func(t *testing.T) { t.Parallel(); claimsCRUD(t, newDriver) })
	t.Run("ClaimsExpire", func(t *testing.T) { t.Parallel(); claimsExpire(t, newDriver) })
	t.Run("OwnershipAndPause", func(t *testing.T) { t.Parallel(); ownershipAndPause(t, newDriver) })
	t.Run("UnverifiedDomains", func(t *testing.T) { t.Parallel(); unverifiedDomains(t, newDriver) })
	t.Run("Disputes", func(t *testing.T) { t.Parallel(); disputesCRUD(t, newDriver) })
	t.Run("DisputeStaffReads", func(t *testing.T) { t.Parallel(); disputeStaffReads(t, newDriver) })
}

func claimsCRUD(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	claim := newClaim(t, orgA.ID, "claimed.example", 1)
	require.NoError(t, stores.Domains.CreateDomainClaim(ctx, orgA.ID, claim))

	got, err := stores.Domains.GetDomainClaim(ctx, orgA.ID, claim.ID)
	require.NoError(t, err)
	assert.Equal(t, claim.Token, got.Token)
	assert.Equal(t, claim.OrgID, got.OrgID)
	sameTime(t, claim.ExpiresAt, got.ExpiresAt)
	byName, err := stores.Domains.GetDomainClaimByName(ctx, orgA.ID, "CLAIMED.example")
	require.NoError(t, err)
	assert.Equal(t, claim.ID, byName.ID, "names compare case-insensitively")

	again := newClaim(t, orgA.ID, "claimed.example", 2)
	require.ErrorIs(t, stores.Domains.CreateDomainClaim(ctx, orgA.ID, again), model.ErrConflict, "one claim per organization and name")
	other := newClaim(t, orgB.ID, "claimed.example", 3)
	require.NoError(t, stores.Domains.CreateDomainClaim(ctx, orgB.ID, other), "two organizations may claim the same name")

	_, err = stores.Domains.GetDomainClaim(ctx, orgB.ID, claim.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's claim is invisible")
	_, err = stores.Domains.GetDomainClaimByName(ctx, orgB.ID, "nothing.example")
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, stores.Domains.DeleteDomainClaim(ctx, orgB.ID, claim.ID), model.ErrNotFound)
	require.NoError(t, stores.Domains.DeleteDomainClaim(ctx, orgA.ID, claim.ID))
	require.ErrorIs(t, stores.Domains.DeleteDomainClaim(ctx, orgA.ID, claim.ID), model.ErrNotFound)

	for _, bad := range []model.DomainClaim{
		{OrgID: orgA.ID, Name: "x.example", Token: "t", CreatedAt: at(1), ExpiresAt: at(2)},
		{ID: model.NewDomainID(newUUID(t)), OrgID: orgA.ID, Name: "x.example", Token: "t", CreatedAt: at(2), ExpiresAt: at(2)},
		{ID: model.NewDomainID(newUUID(t)), OrgID: orgB.ID, Name: "x.example", Token: "t", CreatedAt: at(1), ExpiresAt: at(2)},
	} {
		require.ErrorIs(t, stores.Domains.CreateDomainClaim(ctx, orgA.ID, bad), model.ErrInvalid)
	}
}

func claimsExpire(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, tx := newDriver(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	early := newClaim(t, orgA.ID, "early.example", 1)
	late := newClaim(t, orgB.ID, "late.example", 50)
	require.NoError(t, stores.Domains.CreateDomainClaim(ctx, orgA.ID, early))
	require.NoError(t, stores.Domains.CreateDomainClaim(ctx, orgB.ID, late))

	n, err := stores.Domains.ExpireDomainClaims(ctx, early.ExpiresAt.Add(-time.Second), 10)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is due before its expiry")
	n, err = stores.Domains.ExpireDomainClaims(ctx, early.ExpiresAt, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "a claim expires at its ExpiresAt, across organizations")
	_, err = stores.Domains.GetDomainClaim(ctx, orgA.ID, early.ID)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Domains.GetDomainClaim(ctx, orgB.ID, late.ID)
	require.NoError(t, err)

	// Inside a tenant transaction only that tenant's claims expire.
	require.NoError(t, tx.InTenantTx(ctx, orgA.ID, func(ctx context.Context, inner ports.Stores) error {
		n, err := inner.Domains.ExpireDomainClaims(ctx, late.ExpiresAt, 10)
		require.NoError(t, err)
		assert.Zero(t, n)
		return nil
	}))
	n, err = stores.Domains.ExpireDomainClaims(ctx, late.ExpiresAt, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = stores.Domains.ExpireDomainClaims(ctx, time.Time{}, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Domains.ExpireDomainClaims(ctx, at(1), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func ownershipAndPause(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	org := newOrg(t, stores)
	inherited := newDomain(t, org.ID, 1)
	inherited.OwnershipInherited = true
	require.NoError(t, stores.Domains.CreateDomain(ctx, org.ID, inherited))
	got, err := stores.Domains.GetDomain(ctx, org.ID, inherited.ID)
	require.NoError(t, err)
	assert.True(t, got.OwnershipInherited, "the flag is stored at creation")
	assert.True(t, got.OwnershipMissingSince.IsZero())

	got, err = stores.Domains.SetOwnershipMissingSince(ctx, org.ID, inherited.ID, at(10))
	require.NoError(t, err)
	sameTime(t, at(10), got.OwnershipMissingSince)
	got, err = stores.Domains.SetOwnershipMissingSince(ctx, org.ID, inherited.ID, time.Time{})
	require.NoError(t, err)
	assert.True(t, got.OwnershipMissingSince.IsZero(), "the zero time clears it")

	got, err = stores.Domains.PauseDomain(ctx, org.ID, inherited.ID, model.PausedOwnershipLost)
	require.NoError(t, err)
	assert.Equal(t, model.DomainPaused, got.Status)
	assert.Equal(t, model.PausedOwnershipLost, got.PausedReason)
	got, err = stores.Domains.GetDomain(ctx, org.ID, inherited.ID)
	require.NoError(t, err)
	assert.Equal(t, model.PausedOwnershipLost, got.PausedReason)

	got, err = stores.Domains.UpdateDomainStatus(ctx, org.ID, inherited.ID, model.DomainPending, at(20))
	require.NoError(t, err)
	assert.Empty(t, got.PausedReason, "leaving paused clears the reason")

	_, err = stores.Domains.PauseDomain(ctx, org.ID, inherited.ID, "")
	require.ErrorIs(t, err, model.ErrInvalid)
	other := newOrg(t, stores)
	_, err = stores.Domains.PauseDomain(ctx, other.ID, inherited.ID, model.PausedOwnershipLost)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = stores.Domains.SetOwnershipMissingSince(ctx, other.ID, inherited.ID, at(1))
	require.ErrorIs(t, err, model.ErrNotFound)
}

func unverifiedDomains(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, tx := newDriver(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	old := storedDomain(ctx, t, stores, orgA.ID, 1, model.DomainPending)
	oldPaused := storedDomain(ctx, t, stores, orgB.ID, 2, model.DomainPaused)
	storedDomain(ctx, t, stores, orgA.ID, 3, model.DomainActive)    // verified: never listed
	storedDomain(ctx, t, stores, orgA.ID, 4, model.DomainSuspended) // suspended: left to staff
	storedDomain(ctx, t, stores, orgB.ID, 500, model.DomainPending) // too new

	refs, err := stores.Domains.ListUnverifiedDomains(ctx, at(100), 10)
	require.NoError(t, err)
	assert.Equal(t, []model.DomainRef{{OrgID: orgA.ID, DomainID: old.ID}, {OrgID: orgB.ID, DomainID: oldPaused.ID}}, refs,
		"oldest first, across organizations, without verified, suspended or recent domains")
	refs, err = stores.Domains.ListUnverifiedDomains(ctx, at(100), 1)
	require.NoError(t, err)
	assert.Len(t, refs, 1, "bounded by the limit")
	require.NoError(t, tx.InTenantTx(ctx, orgB.ID, func(ctx context.Context, inner ports.Stores) error {
		refs, err := inner.Domains.ListUnverifiedDomains(ctx, at(100), 10)
		require.NoError(t, err)
		assert.Equal(t, []model.DomainRef{{OrgID: orgB.ID, DomainID: oldPaused.ID}}, refs, "a tenant transaction sees only its tenant")
		return nil
	}))
	_, err = stores.Domains.ListUnverifiedDomains(ctx, time.Time{}, 1)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Domains.ListUnverifiedDomains(ctx, at(1), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func disputesCRUD(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, _ := newDriver(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	dispute := newDispute(t, orgA.ID, "mine.example", 1)
	require.NoError(t, stores.Disputes.CreateDomainDispute(ctx, orgA.ID, dispute))
	require.ErrorIs(t, stores.Disputes.CreateDomainDispute(ctx, orgA.ID, newDispute(t, orgA.ID, "MINE.example", 2)), model.ErrConflict,
		"one open dispute per organization and name")
	require.NoError(t, stores.Disputes.CreateDomainDispute(ctx, orgB.ID, newDispute(t, orgB.ID, "mine.example", 3)))

	got, err := stores.Disputes.GetOpenDomainDisputeByName(ctx, orgA.ID, "mine.example")
	require.NoError(t, err)
	assert.Equal(t, dispute.ID, got.ID)
	assert.Equal(t, model.DisputeOpen, got.Status)
	assert.Equal(t, dispute.Contact, got.Contact)
	n, err := stores.Disputes.CountOpenDomainDisputes(ctx, orgA.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	_, err = stores.Disputes.GetOpenDomainDisputeByName(ctx, orgB.ID, "other.example")
	require.ErrorIs(t, err, model.ErrNotFound)

	resolution := model.DisputeResolution{
		Decision: model.DecisionReject, Reason: "no proof of ownership", Ticket: "ABUSE-7", ResolvedBy: "staff_ada", ResolvedAt: at(9),
	}
	for _, bad := range []model.DisputeResolution{
		{Decision: "maybe", Reason: "r", Ticket: "t", ResolvedBy: "s", ResolvedAt: at(1)},
		{Decision: model.DecisionReject, Ticket: "t", ResolvedBy: "s", ResolvedAt: at(1)},
		{Decision: model.DecisionReject, Reason: "r", ResolvedBy: "s", ResolvedAt: at(1)},
		{Decision: model.DecisionReject, Reason: "r", Ticket: "t", ResolvedAt: at(1)},
		{Decision: model.DecisionReject, Reason: "r", Ticket: "t", ResolvedBy: "s"},
	} {
		_, err := stores.Disputes.ResolveDomainDispute(ctx, orgA.ID, dispute.ID, bad)
		require.ErrorIs(t, err, model.ErrInvalid)
	}
	_, err = stores.Disputes.ResolveDomainDispute(ctx, orgB.ID, dispute.ID, resolution)
	require.ErrorIs(t, err, model.ErrNotFound, "another organization cannot resolve it")
	resolved, err := stores.Disputes.ResolveDomainDispute(ctx, orgA.ID, dispute.ID, resolution)
	require.NoError(t, err)
	assert.Equal(t, model.DisputeRejected, resolved.Status)
	assert.Equal(t, "ABUSE-7", resolved.Ticket)
	assert.Equal(t, "staff_ada", resolved.ResolvedBy)
	sameTime(t, at(9), resolved.ResolvedAt)
	_, err = stores.Disputes.ResolveDomainDispute(ctx, orgA.ID, dispute.ID, resolution)
	require.ErrorIs(t, err, model.ErrNotFound, "a resolved dispute cannot be resolved again")
	_, err = stores.Disputes.GetOpenDomainDisputeByName(ctx, orgA.ID, "mine.example")
	require.ErrorIs(t, err, model.ErrNotFound, "no longer open")
	require.NoError(t, stores.Disputes.CreateDomainDispute(ctx, orgA.ID, newDispute(t, orgA.ID, "mine.example", 10)), "a new dispute may follow a resolved one")

	bad := newDispute(t, orgA.ID, "x.example", 1)
	bad.Contact = ""
	require.ErrorIs(t, stores.Disputes.CreateDomainDispute(ctx, orgA.ID, bad), model.ErrInvalid)
}

func disputeStaffReads(t *testing.T, newDriver TxFactory) {
	t.Helper()
	ctx := t.Context()
	stores, tx := newDriver(t)
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	first, second, third := newDispute(t, orgA.ID, "one.example", 1), newDispute(t, orgB.ID, "two.example", 2), newDispute(t, orgA.ID, "three.example", 3)
	for _, dispute := range []*model.DomainDispute{&first, &second, &third} {
		require.NoError(t, stores.Disputes.CreateDomainDispute(ctx, dispute.OrgID, *dispute))
	}
	_, err := stores.Disputes.ResolveDomainDispute(ctx, orgA.ID, third.ID, model.DisputeResolution{
		Decision: model.DecisionTransfer, Reason: "proved it", Ticket: "T-1", ResolvedBy: "staff_ada", ResolvedAt: at(9),
	})
	require.NoError(t, err)

	got, err := stores.Disputes.GetDomainDispute(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, orgB.ID, got.OrgID, "staff read a dispute of any organization")
	_, err = stores.Disputes.GetDomainDispute(ctx, model.NewDisputeID(newUUID(t)))
	require.ErrorIs(t, err, model.ErrNotFound)

	all, err := stores.Disputes.ListDomainDisputes(ctx, model.DomainDisputeQuery{Limit: 10})
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, []model.DisputeID{first.ID, second.ID, third.ID}, []model.DisputeID{all[0].ID, all[1].ID, all[2].ID}, "oldest first")
	open, err := stores.Disputes.ListDomainDisputes(ctx, model.DomainDisputeQuery{Status: model.DisputeOpen, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, open, 2)
	page, err := stores.Disputes.ListDomainDisputes(ctx, model.DomainDisputeQuery{Limit: 1, After: first.ID, AfterCreatedAt: first.CreatedAt})
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, second.ID, page[0].ID, "the cursor continues after the given dispute")

	require.NoError(t, tx.InTenantTx(ctx, orgA.ID, func(ctx context.Context, inner ports.Stores) error {
		own, err := inner.Disputes.ListDomainDisputes(ctx, model.DomainDisputeQuery{Limit: 10})
		require.NoError(t, err)
		assert.Len(t, own, 2, "inside a tenant transaction only that tenant's disputes")
		_, err = inner.Disputes.GetDomainDispute(ctx, second.ID)
		require.ErrorIs(t, err, model.ErrNotFound)
		return nil
	}))

	for _, bad := range []model.DomainDisputeQuery{{Limit: 0}, {Limit: 101}, {Limit: 1, Status: "x"}, {Limit: 1, After: first.ID}} {
		_, err := stores.Disputes.ListDomainDisputes(ctx, bad)
		require.ErrorIs(t, err, model.ErrInvalid)
	}
}
