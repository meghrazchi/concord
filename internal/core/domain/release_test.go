package domain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestUnverifiedDomainIsReleasedAfterThePollingWindow(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fix := newFixture(t, withEvents(events))
	ctx := t.Context()
	reconciler := newReconciler(t, fix)
	stale, _ := fix.create(fix.adminA, "stale.test")
	paused, _ := fix.create(fix.adminA, "paused.test")
	_, err := fix.svc.Update(ctx, fix.adminA, string(paused.ID), Update{Paused: new(true)})
	require.NoError(t, err)
	verified, plan := fix.create(fix.adminA, "live.test")
	fix.activate(fix.adminA, verified, plan)

	fix.clock.Advance(DefaultReconcilePendingExpiry - time.Minute)
	fresh, _ := fix.create(fix.adminA, "fresh.test")
	released, err := reconciler.Release(ctx)
	require.NoError(t, err)
	assert.Zero(t, released, "nothing is released inside the window")

	fix.clock.Advance(time.Hour) // stale and paused are now past 7 days; fresh is not
	released, err = reconciler.Release(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, released, "both domains that never became active are released")
	for _, id := range []model.DomainID{stale.ID, paused.ID} {
		_, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, id)
		require.ErrorIs(t, err, model.ErrNotFound, "released means deleted")
		keys, err := fix.stores.Domains.ListDKIMKeys(ctx, fix.orgA, id)
		assert.Empty(t, keys)
		require.ErrorIs(t, err, model.ErrNotFound, "with its DKIM keys")
	}
	for _, id := range []model.DomainID{verified.ID, fresh.ID} {
		_, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, id)
		require.NoError(t, err, "a verified or recent domain stays")
	}

	require.Len(t, events.ends, 2)
	for _, end := range events.ends {
		assert.Equal(t, model.DomainReleased, end.Reason)
		assert.Equal(t, fix.orgA, end.OrgID)
	}
	assert.Equal(t, 2, countOf(fix.systemAudits(fix.orgA), ActionRelease), "audited with actor system")

	_, _, err = fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "stale.test"})
	require.NoError(t, err)
	_, err = fix.stores.Domains.GetDomainByName(ctx, fix.orgB, "stale.test")
	require.NoError(t, err, "the name became available to another organization, as a domain of its own")

	released, err = reconciler.Release(ctx)
	require.NoError(t, err)
	assert.Zero(t, released, "a second pass finds nothing")
}

func countOf(actions []string, want string) int {
	n := 0
	for _, a := range actions {
		if a == want {
			n++
		}
	}
	return n
}

func TestReleaseRevokesCredentialsAndRemovesLapsedClaims(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	reconciler := newReconciler(t, fix)
	stale, _ := fix.create(fix.adminA, "stale.test")
	bound := fix.bindCredential(fix.orgA, "key_bound", stale.ID)
	fix.create(fix.adminA, "claimed.test")
	claim, _, err := fix.svc.Create(ctx, fix.adminB, CreateInput{Name: "claimed.test"})
	require.NoError(t, err)

	fix.clock.Advance(DefaultReconcilePendingExpiry + time.Second)
	_, err = reconciler.Release(ctx)
	require.NoError(t, err)
	assert.Contains(t, fix.revoked.all(), bound.ID, "credentials bound to the domain are revoked and their cache ended")
	_, err = fix.stores.Domains.GetDomainClaim(ctx, fix.orgB, claim.ID)
	require.ErrorIs(t, err, model.ErrNotFound, "the lapsed claim was purged")
}

func TestReleaseFailuresAreCountedNotFatal(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, withEvents(&recordingEvents{err: errors.New("webhook store down")}))
	ctx := t.Context()
	reconciler := newReconciler(t, fix)
	stale, _ := fix.create(fix.adminA, "stale.test")
	fix.clock.Advance(DefaultReconcilePendingExpiry + time.Second)
	released, err := reconciler.Release(ctx)
	require.NoError(t, err)
	assert.Zero(t, released)
	_, err = fix.stores.Domains.GetDomain(ctx, fix.orgA, stale.ID)
	require.NoError(t, err, "a failed notification rolls the release back; the next pass retries")
}

func TestRunReleasesWhileItPolls(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	reconciler, err := fix.svc.NewReconciler(ReconcileConfig{PollInterval: time.Millisecond})
	require.NoError(t, err)
	stale, _ := fix.create(fix.adminA, "stale.test")
	fix.clock.Advance(DefaultReconcilePendingExpiry + time.Second)
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- reconciler.Run(runCtx) }()
	require.Eventually(t, func() bool {
		_, err := fix.stores.Domains.GetDomain(ctx, fix.orgA, stale.ID)
		return errors.Is(err, model.ErrNotFound)
	}, 5*time.Second, 5*time.Millisecond, "the loop releases the domain")
	stop()
	require.NoError(t, <-done)
}
