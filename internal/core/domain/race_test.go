package domain

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

type freshKey struct{}

// racingResolver answers lookups marked fresh from fresh, and every other
// lookup from stale (DNS as it was before a record was published). The
// first stale lookup runs hook before it answers: the moment a concurrent
// check commits while the first check's lookups are in flight.
type racingResolver struct {
	stale, fresh *static.Resolver
	hook         func(ctx context.Context)
	fired        atomic.Bool
}

func (r *racingResolver) pick(ctx context.Context) *static.Resolver {
	if ctx.Value(freshKey{}) != nil {
		return r.fresh
	}
	if r.fired.CompareAndSwap(false, true) {
		r.hook(context.WithValue(ctx, freshKey{}, true))
	}
	return r.stale
}

func (r *racingResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	return r.pick(ctx).LookupTXT(ctx, name)
}

func (r *racingResolver) LookupMX(ctx context.Context, name string) ([]model.MX, error) {
	return r.pick(ctx).LookupMX(ctx, name)
}

func (r *racingResolver) LookupCNAME(ctx context.Context, name string) (string, error) {
	return r.pick(ctx).LookupCNAME(ctx, name)
}

func (r *racingResolver) LookupSRV(ctx context.Context, name string) ([]model.SRV, error) {
	return r.pick(ctx).LookupSRV(ctx, name)
}

func newRacingFixture(t *testing.T, events *recordingEvents) (*fixture, *racingResolver) {
	t.Helper()
	rr := &racingResolver{stale: static.New(), fresh: static.New()}
	f := newFixture(t, withEvents(events), func(d *Deps) { d.Resolver = rr })
	f.resolver = rr.fresh // publish() changes what fresh lookups see
	return f, rr
}

// A customer's Verify commits while the reconciler's lookups (which still
// see the old DNS) are in flight: the reconciler must not apply its stale
// result to the fresh status.
func TestReconcilerDoesNotUndoAFresherVerify(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fixture, rr := newRacingFixture(t, events)
	r := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)
	rr.hook = func(ctx context.Context) {
		fixture.clock.Advance(time.Second)
		got, _, err := fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
		require.NoError(t, err)
		require.Equal(t, model.DomainActive, got.Status)
	}

	runOnce(t, r, 1)
	got := fixture.domain(domain.ID)
	assert.Equal(t, model.DomainActive, got.Status, "the stale check does not undo the verification")
	assert.Zero(t, got.CheckFailures)
	assert.Equal(t, fixture.clock.Now().Add(DefaultReconcileActiveInterval), got.NextCheckAt, "scheduled from the fresher result")
	checks, err := fixture.stores.Domains.ListDNSChecks(t.Context(), fixture.orgA, domain.ID)
	require.NoError(t, err)
	require.Len(t, checks, len(plan))
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckVerified, c.Status, c.Record.Name)
		assert.Equal(t, epoch.Add(time.Second), c.CheckedAt, "the verification's results are kept")
	}
	assert.Equal(t, [][2]model.DomainStatus{{model.DomainPending, model.DomainActive}}, events.transitions())
	assert.Empty(t, fixture.systemAudits(fixture.orgA), "no spurious reconciler transition")
}

// The reverse: a scheduled check commits while a Verify's lookups are in
// flight. Verify reports the fresher result instead of overwriting it.
func TestVerifyDoesNotUndoAFresherScheduledCheck(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	fixture, rr := newRacingFixture(t, events)
	r := newReconciler(t, fixture)
	domain, plan := fixture.create(fixture.adminA, "acme.test")
	fixture.publish(plan)
	rr.hook = func(ctx context.Context) {
		fixture.clock.Advance(time.Second)
		n, err := r.RunOnce(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	got, checks, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "Verify reports the committed status")
	require.Len(t, checks, len(plan))
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckVerified, c.Status, c.Record.Name)
		assert.Equal(t, epoch.Add(time.Second), c.CheckedAt)
	}
	assert.Equal(t, model.DomainActive, fixture.domain(domain.ID).Status)
	stored, err := fixture.stores.Domains.ListDNSChecks(t.Context(), fixture.orgA, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, checks, stored)
	assert.Equal(t, [][2]model.DomainStatus{{model.DomainPending, model.DomainActive}}, events.transitions())
}
