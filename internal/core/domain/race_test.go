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
	f, rr := newRacingFixture(t, events)
	r := newReconciler(t, f)
	d, plan := f.create(f.adminA, "acme.test")
	f.publish(plan)
	rr.hook = func(ctx context.Context) {
		f.clock.Advance(time.Second)
		got, _, err := f.svc.Verify(ctx, f.adminA, string(d.ID), "")
		require.NoError(t, err)
		require.Equal(t, model.DomainActive, got.Status)
	}

	runOnce(t, r, 1)
	got := f.domain(d.ID)
	assert.Equal(t, model.DomainActive, got.Status, "the stale check does not undo the verification")
	assert.Zero(t, got.CheckFailures)
	assert.Equal(t, f.clock.Now().Add(DefaultReconcileActiveInterval), got.NextCheckAt, "scheduled from the fresher result")
	checks, err := f.stores.Domains.ListDNSChecks(t.Context(), f.orgA, d.ID)
	require.NoError(t, err)
	require.Len(t, checks, len(plan))
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckVerified, c.Status, c.Record.Name)
		assert.Equal(t, epoch.Add(time.Second), c.CheckedAt, "the verification's results are kept")
	}
	assert.Equal(t, [][2]model.DomainStatus{{model.DomainPending, model.DomainActive}}, events.transitions())
	assert.Empty(t, f.systemAudits(f.orgA), "no spurious reconciler transition")
}

// The reverse: a scheduled check commits while a Verify's lookups are in
// flight. Verify reports the fresher result instead of overwriting it.
func TestVerifyDoesNotUndoAFresherScheduledCheck(t *testing.T) {
	t.Parallel()
	events := &recordingEvents{}
	f, rr := newRacingFixture(t, events)
	r := newReconciler(t, f)
	d, plan := f.create(f.adminA, "acme.test")
	f.publish(plan)
	rr.hook = func(ctx context.Context) {
		f.clock.Advance(time.Second)
		n, err := r.RunOnce(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}

	got, checks, err := f.svc.Verify(t.Context(), f.adminA, string(d.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status, "Verify reports the committed status")
	require.Len(t, checks, len(plan))
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckVerified, c.Status, c.Record.Name)
		assert.Equal(t, epoch.Add(time.Second), c.CheckedAt)
	}
	assert.Equal(t, model.DomainActive, f.domain(d.ID).Status)
	stored, err := f.stores.Domains.ListDNSChecks(t.Context(), f.orgA, d.ID)
	require.NoError(t, err)
	assert.Equal(t, checks, stored)
	assert.Equal(t, [][2]model.DomainStatus{{model.DomainPending, model.DomainActive}}, events.transitions())
}
