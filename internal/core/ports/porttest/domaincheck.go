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

// storedDomain creates a domain created at at(n) in status and returns it.
func storedDomain(ctx context.Context, t *testing.T, s ports.Stores, orgID model.OrgID, n int, status model.DomainStatus) model.Domain {
	t.Helper()
	d := newDomain(t, orgID, n)
	require.NoError(t, s.Domains.CreateDomain(ctx, orgID, d))
	if status != model.DomainPending {
		var err error
		d, err = s.Domains.UpdateDomainStatus(ctx, orgID, d.ID, status, at(n))
		require.NoError(t, err)
	}
	return d
}

func claimedIDs(ds []model.Domain) []model.DomainID {
	out := make([]model.DomainID, len(ds))
	for i := range ds {
		out[i] = ds[i].ID
	}
	return out
}

// runDomainCheckSuite checks ClaimDomainChecks and ScheduleDomainCheck.
func runDomainCheckSuite(t *testing.T, newStores Factory) {
	t.Helper()
	const lease = time.Minute

	t.Run("claim spans organizations, skips leased and unchecked statuses", func(t *testing.T) {
		stores := newStores(t)
		a, b := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		pending := storedDomain(ctx, t, stores, a.ID, 100, model.DomainPending)
		active := storedDomain(ctx, t, stores, b.ID, 1, model.DomainActive)
		degraded := storedDomain(ctx, t, stores, a.ID, 2, model.DomainDegradedDNS)
		storedDomain(ctx, t, stores, a.ID, 3, model.DomainPaused)
		storedDomain(ctx, t, stores, b.ID, 4, model.DomainSuspended)
		storedDomain(ctx, t, stores, b.ID, 5, model.DomainPending) // created before pendingSince: expired

		claimed, err := stores.Domains.ClaimDomainChecks(ctx, at(200), lease, at(50), 10)
		require.NoError(t, err)
		assert.ElementsMatch(t, []model.DomainID{pending.ID, active.ID, degraded.ID}, claimedIDs(claimed))
		for i := range claimed {
			d := &claimed[i]
			sameTime(t, at(200).Add(lease), d.NextCheckAt, "the claim sets the lease")
			assert.True(t, d.LastCheckedAt.IsZero())
			assert.Zero(t, d.CheckFailures)
			got, err := stores.Domains.GetDomain(ctx, d.OrgID, d.ID)
			require.NoError(t, err)
			sameTime(t, d.NextCheckAt, got.NextCheckAt, "the lease is stored")
			assert.Equal(t, d.Status, got.Status)
			assert.Equal(t, d.Name, got.Name)
		}

		claimed, err = stores.Domains.ClaimDomainChecks(ctx, at(200).Add(lease-time.Second), lease, at(50), 10)
		require.NoError(t, err)
		assert.Empty(t, claimed, "leased domains are not claimed again")
		claimed, err = stores.Domains.ClaimDomainChecks(ctx, at(200).Add(lease), lease, at(50), 10)
		require.NoError(t, err)
		assert.Len(t, claimed, 3, "claimable again once the lease ended")
	})

	t.Run("schedule, fencing and due order", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		first := storedDomain(ctx, t, stores, org.ID, 1, model.DomainActive)
		storedDomain(ctx, t, stores, org.ID, 2, model.DomainActive)

		claimed, err := stores.Domains.ClaimDomainChecks(ctx, at(10), lease, at(0), 10)
		require.NoError(t, err)
		require.Len(t, claimed, 2)
		for i := range claimed {
			d := &claimed[i]
			next := at(1000)
			if d.ID == first.ID {
				next = at(500)
			}
			require.NoError(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, d.ID, model.DomainCheckSchedule{
				Claim: d.NextCheckAt, CheckedAt: at(11), NextCheckAt: next, Failures: 3,
			}))
			require.ErrorIs(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, d.ID, model.DomainCheckSchedule{
				Claim: d.NextCheckAt, CheckedAt: at(11), NextCheckAt: next,
			}), model.ErrConflict, "a used claim no longer holds")
		}
		got, err := stores.Domains.GetDomain(ctx, org.ID, first.ID)
		require.NoError(t, err)
		sameTime(t, at(11), got.LastCheckedAt)
		sameTime(t, at(500), got.NextCheckAt)
		assert.Equal(t, 3, got.CheckFailures)

		claimed, err = stores.Domains.ClaimDomainChecks(ctx, at(499), lease, at(0), 10)
		require.NoError(t, err)
		assert.Empty(t, claimed, "nothing is due before its next check")

		fresh := storedDomain(ctx, t, stores, org.ID, 3, model.DomainPending)
		claimed, err = stores.Domains.ClaimDomainChecks(ctx, at(2000), lease, at(0), 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, fresh.ID, claimed[0].ID, "never-checked domains first")
		claimed, err = stores.Domains.ClaimDomainChecks(ctx, at(2000), lease, at(0), 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, first.ID, claimed[0].ID, "then the earliest due")

		// A reconciler whose lease ran out loses the domain to the next claim.
		stale := claimed[0]
		retaken, err := stores.Domains.ClaimDomainChecks(ctx, stale.NextCheckAt, lease, at(0), 10)
		require.NoError(t, err)
		require.Contains(t, claimedIDs(retaken), first.ID)
		require.ErrorIs(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, first.ID, model.DomainCheckSchedule{
			Claim: stale.NextCheckAt, CheckedAt: at(2001), NextCheckAt: at(9000),
		}), model.ErrConflict)
	})

	t.Run("concurrent claims never share a domain", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		for i := range 8 {
			storedDomain(ctx, t, s, org.ID, i, model.DomainActive)
		}
		results := race(raceCount, func(int) []model.Domain {
			got, err := s.Domains.ClaimDomainChecks(ctx, at(100), lease, at(0), 2)
			if err != nil {
				return nil
			}
			return got
		})
		seen := map[model.DomainID]bool{}
		for _, r := range results {
			for i := range r {
				assert.False(t, seen[r[i].ID], "domain %s claimed twice", r[i].ID)
				seen[r[i].ID] = true
			}
		}
		assert.Len(t, seen, 8)
	})

	t.Run("errors", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		domain := storedDomain(ctx, t, stores, org.ID, 0, model.DomainActive)
		_, err := stores.Domains.ClaimDomainChecks(ctx, at(1), 0, at(0), 1)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Domains.ClaimDomainChecks(ctx, at(1), lease, at(0), 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = stores.Domains.ClaimDomainChecks(ctx, time.Time{}, lease, at(0), 1)
		require.ErrorIs(t, err, model.ErrInvalid)

		claimed, err := stores.Domains.ClaimDomainChecks(ctx, at(1), lease, at(0), 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		good := model.DomainCheckSchedule{Claim: claimed[0].NextCheckAt, CheckedAt: at(2), NextCheckAt: at(3)}
		for _, mutate := range []func(*model.DomainCheckSchedule){
			func(s *model.DomainCheckSchedule) { s.Claim = time.Time{} },
			func(s *model.DomainCheckSchedule) { s.CheckedAt = time.Time{} },
			func(s *model.DomainCheckSchedule) { s.NextCheckAt = time.Time{} },
			func(s *model.DomainCheckSchedule) { s.Failures = -1 },
		} {
			bad := good
			mutate(&bad)
			require.ErrorIs(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, domain.ID, bad), model.ErrInvalid)
		}
		require.ErrorIs(t, stores.Domains.ScheduleDomainCheck(ctx, other.ID, domain.ID, good), model.ErrNotFound, "another tenant's domain")
		require.ErrorIs(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, model.NewDomainID(newUUID(t)), good), model.ErrNotFound)
		require.NoError(t, stores.Domains.ScheduleDomainCheck(ctx, org.ID, domain.ID, good))
	})
}
