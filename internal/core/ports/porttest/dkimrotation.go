package porttest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// putKey stores k and fails the test on error.
func putKey(ctx context.Context, t *testing.T, s ports.Stores, k model.DKIMKey) {
	t.Helper()
	require.NoError(t, s.Domains.PutDKIMKey(ctx, k.OrgID, k))
}

func rotationIDs(refs []model.DKIMRotationRef) []model.DomainID {
	out := make([]model.DomainID, len(refs))
	for i := range refs {
		out[i] = refs[i].DomainID
	}
	return out
}

// runDKIMRotationSuite checks the rotation fields of DKIM keys and
// ListDKIMRotationDue.
func runDKIMRotationSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("rotation times round-trip", func(t *testing.T) {
		stores := newStores(t)
		ctx := t.Context()
		org := newOrg(t, stores)
		domain := storedDomain(ctx, t, stores, org.ID, 0, model.DomainActive)
		k := newDKIMKey(domain, "c1", model.DKIMRSASHA256, 1)
		k.Status = model.DKIMKeyRetired
		k.ActivatedAt, k.PendingVerifiedAt, k.RetiredAt = at(2), at(3), at(4)
		putKey(ctx, t, stores, k)
		keys, err := stores.Domains.ListDKIMKeys(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		require.Len(t, keys, 1)
		sameTime(t, at(2), keys[0].ActivatedAt)
		sameTime(t, at(3), keys[0].PendingVerifiedAt)
		sameTime(t, at(4), keys[0].RetiredAt)
		assert.True(t, keys[0].ErasedAt.IsZero())
		assert.Equal(t, k.PrivateKeySealed, keys[0].PrivateKeySealed)

		k.ErasedAt, k.PrivateKeySealed = at(5), nil
		putKey(ctx, t, stores, k)
		keys, err = stores.Domains.ListDKIMKeys(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		require.Len(t, keys, 1)
		sameTime(t, at(5), keys[0].ErasedAt)
		assert.True(t, keys[0].Erased())
		assert.Empty(t, keys[0].PrivateKeySealed, "an erased key keeps no private key")
		assert.Equal(t, k.PublicKey, keys[0].PublicKey, "the public key stays for the audit trail")

		zero := newDKIMKey(domain, "c0", model.DKIMRSASHA256, 1)
		putKey(ctx, t, stores, zero)
		keys, err = stores.Domains.ListDKIMKeys(ctx, org.ID, domain.ID)
		require.NoError(t, err)
		for i := range keys {
			if got := &keys[i]; got.Selector == "c0" {
				assert.True(t, got.ActivatedAt.IsZero(), "unset times stay zero")
				sameTime(t, at(1), got.ActiveSince(), "ActiveSince falls back to CreatedAt")
			}
		}
	})

	t.Run("erasure rules", func(t *testing.T) {
		stores := newStores(t)
		ctx := t.Context()
		org := newOrg(t, stores)
		d := storedDomain(ctx, t, stores, org.ID, 0, model.DomainActive)
		bad := map[string]func(k *model.DKIMKey){
			"erased active key":             func(k *model.DKIMKey) { k.ErasedAt, k.PrivateKeySealed = at(2), nil },
			"erased key with a private key": func(k *model.DKIMKey) { k.Status, k.ErasedAt = model.DKIMKeyRetired, at(2) },
			"retired key without a key":     func(k *model.DKIMKey) { k.Status, k.PrivateKeySealed = model.DKIMKeyRetired, nil },
		}
		for name, mutate := range bad {
			k := newDKIMKey(d, "e1", model.DKIMRSASHA256, 1)
			mutate(&k)
			require.ErrorIs(t, stores.Domains.PutDKIMKey(ctx, org.ID, k), model.ErrInvalid, name)
		}
	})

	t.Run("one pending key per algorithm", func(t *testing.T) {
		stores := newStores(t)
		ctx := t.Context()
		org := newOrg(t, stores)
		domain := storedDomain(ctx, t, stores, org.ID, 0, model.DomainActive)
		other := storedDomain(ctx, t, stores, org.ID, 0, model.DomainActive)
		pendingKey := newDKIMKey(domain, "p1", model.DKIMRSASHA256, 1)
		pendingKey.Status = model.DKIMKeyPending
		putKey(ctx, t, stores, pendingKey)
		pendingKey.PendingVerifiedAt = at(2)
		putKey(ctx, t, stores, pendingKey) // replacing the same key is not a second one

		ed := newDKIMKey(domain, "p1", model.DKIMEd25519SHA256, 1)
		ed.Status = model.DKIMKeyPending
		putKey(ctx, t, stores, ed) // another algorithm
		elsewhere := newDKIMKey(other, "p2", model.DKIMRSASHA256, 1)
		elsewhere.Status = model.DKIMKeyPending
		putKey(ctx, t, stores, elsewhere) // another domain

		p2 := newDKIMKey(domain, "p2", model.DKIMRSASHA256, 1)
		p2.Status = model.DKIMKeyPending
		require.ErrorIs(t, stores.Domains.PutDKIMKey(ctx, org.ID, p2), model.ErrConflict)

		pendingKey.Status = model.DKIMKeyActive
		putKey(ctx, t, stores, pendingKey)
		putKey(ctx, t, stores, p2) // the slot is free once p1 is no longer pending
	})

	t.Run("due domains", func(t *testing.T) { runDKIMRotationDueCases(t, newStores(t)) })

	t.Run("due query errors", func(t *testing.T) {
		s := newStores(t)
		for name, q := range map[string]model.DKIMRotationQuery{
			"no active time":  {RetiredBefore: at(1), Limit: 1},
			"no retired time": {ActiveBefore: at(1), Limit: 1},
			"zero limit":      {ActiveBefore: at(1), RetiredBefore: at(1)},
			"limit too large": {ActiveBefore: at(1), RetiredBefore: at(1), Limit: model.MaxDKIMRotationBatch + 1},
		} {
			_, err := s.Domains.ListDKIMRotationDue(t.Context(), q)
			require.ErrorIs(t, err, model.ErrInvalid, name)
		}
	})
}

// runDKIMRotationDueCases checks which domains ListDKIMRotationDue
// returns, across organizations, and its keyset paging.
func runDKIMRotationDueCases(t *testing.T, stores ports.Stores) {
	t.Helper()
	ctx := t.Context()
	orgA, orgB := newOrg(t, stores), newOrg(t, stores)
	old := storedDomain(ctx, t, stores, orgA.ID, 0, model.DomainActive)
	putKey(ctx, t, stores, newDKIMKey(old, "s1", model.DKIMRSASHA256, 1))

	young := storedDomain(ctx, t, stores, orgA.ID, 0, model.DomainActive)
	putKey(ctx, t, stores, newDKIMKey(young, "s1", model.DKIMRSASHA256, 1))
	fresh := newDKIMKey(young, "s2", model.DKIMRSASHA256, 1)
	fresh.ActivatedAt = at(100) // a rotation switched recently
	putKey(ctx, t, stores, fresh)

	paused := storedDomain(ctx, t, stores, orgA.ID, 0, model.DomainPaused)
	putKey(ctx, t, stores, newDKIMKey(paused, "s1", model.DKIMRSASHA256, 1))
	unverified := storedDomain(ctx, t, stores, orgA.ID, 0, model.DomainPending)
	putKey(ctx, t, stores, newDKIMKey(unverified, "s1", model.DKIMRSASHA256, 1))

	pending := storedDomain(ctx, t, stores, orgB.ID, 0, model.DomainPaused)
	putKey(ctx, t, stores, newDKIMKey(pending, "s1", model.DKIMRSASHA256, 1))
	next := newDKIMKey(pending, "s2", model.DKIMRSASHA256, 50)
	next.Status = model.DKIMKeyPending
	putKey(ctx, t, stores, next)

	retired := storedDomain(ctx, t, stores, orgB.ID, 0, model.DomainDegradedDNS)
	gone := newDKIMKey(retired, "s0", model.DKIMRSASHA256, 1)
	gone.Status, gone.RetiredAt = model.DKIMKeyRetired, at(10)
	putKey(ctx, t, stores, gone)
	putKey(ctx, t, stores, newDKIMKey(retired, "s1", model.DKIMRSASHA256, 100))

	erased := storedDomain(ctx, t, stores, orgB.ID, 0, model.DomainDegradedDNS)
	done := newDKIMKey(erased, "s0", model.DKIMRSASHA256, 1)
	done.Status, done.RetiredAt, done.ErasedAt, done.PrivateKeySealed = model.DKIMKeyRetired, at(10), at(20), nil
	putKey(ctx, t, stores, done)
	putKey(ctx, t, stores, newDKIMKey(erased, "s1", model.DKIMRSASHA256, 100))

	storedDomain(ctx, t, stores, orgA.ID, 0, model.DomainActive) // no keys at all

	query := model.DKIMRotationQuery{ActiveBefore: at(50), RetiredBefore: at(10), Limit: 100}
	got, err := stores.Domains.ListDKIMRotationDue(ctx, query)
	require.NoError(t, err)
	want := []model.DomainID{old.ID, pending.ID, retired.ID}
	assert.ElementsMatch(t, want, rotationIDs(got), "old active keys, pending sets and expired retired keys, across organizations")
	for _, r := range got {
		if r.DomainID == pending.ID {
			assert.Equal(t, orgB.ID, r.OrgID)
		}
	}
	for i := 1; i < len(got); i++ {
		assert.Less(t, got[i-1].DomainID, got[i].DomainID, "ordered by ID")
	}

	query.RetiredBefore = at(9)
	got, err = stores.Domains.ListDKIMRotationDue(ctx, query)
	require.NoError(t, err)
	assert.NotContains(t, rotationIDs(got), retired.ID, "retired too recently")
	query.RetiredBefore, query.ActiveBefore = at(10), at(0)
	got, err = stores.Domains.ListDKIMRotationDue(ctx, query)
	require.NoError(t, err)
	assert.ElementsMatch(t, []model.DomainID{pending.ID, retired.ID}, rotationIDs(got), "keys newer than ActiveBefore are not due")

	query.ActiveBefore, query.Limit = at(50), 1
	var paged []model.DomainID
	for range 10 {
		page, err := stores.Domains.ListDKIMRotationDue(ctx, query)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		require.Len(t, page, 1)
		paged = append(paged, page[0].DomainID)
		query.After = page[0].DomainID
	}
	assert.ElementsMatch(t, want, paged, "keyset paging visits every domain once")
}
