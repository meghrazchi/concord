package dnsprovider

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TestAppliesOfADomainAreSerialized starts a second apply (and a dry run)
// while the first one writes: the second is refused instead of reading
// and writing the zone next to it; the dry run, which writes nothing, runs.
func TestAppliesOfADomainAreSerialized(t *testing.T) {
	t.Parallel()
	hooks := &hookedProviders{}
	env := newFixture(t, hooked(hooks))
	env.zones.AddZone("acme.com", secretToken, customerSPF)
	env.resolver.SetTXT("_spf.acme.example", "v=spf1 ip4:198.51.100.0/24 -all")
	env.connect(env.adminA, env.domA, secretToken)
	env.connect(env.adminB, env.domB, secretToken+"-b")

	var started bool // only the first apply's first append nests (the hook runs on one goroutine)
	var second, dry, otherDomain error
	hooks.app = func(ctx context.Context, next ports.DNSZoneClient, zone string, recs []model.ZoneRecord) error {
		if !started {
			started = true
			_, second = env.svc.Apply(ctx, env.adminA, ApplyInput{DomainID: string(env.domA.ID)})
			_, dry = env.svc.Apply(ctx, env.adminA, ApplyInput{DomainID: string(env.domA.ID), DryRun: true})
			_, otherDomain = env.svc.Apply(ctx, env.adminB, ApplyInput{DomainID: string(env.domB.ID)})
		}
		return next.AppendRecords(ctx, zone, recs)
	}
	require.NoError(t, env.apply(t))
	rej := rejection(t, second)
	assert.Equal(t, reason.Unavailable, rej.Reason)
	assert.Contains(t, rej.Message, "Another apply")
	assert.Equal(t, "5", rej.Metadata["retry_after"])
	require.NoError(t, dry, "a dry run takes no lease")
	require.NoError(t, otherDomain, "leases are per domain")
	assert.Equal(t, []string{"v=spf1 include:_spf.acme.example include:spf.concord.example -all"}, spfAt(env.zones.Records("acme.com")))

	hooks.app = nil
	require.NoError(t, env.apply(t), "the lease is released when the apply ends")
}

// TestConcurrentAppliesKeepOneSPFRecord runs applies of one domain in
// parallel: at most one writes at a time, and the zone ends with one SPF.
func TestConcurrentAppliesKeepOneSPFRecord(t *testing.T) {
	t.Parallel()
	env, z := newFaultyFixture(t, customerSPF)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := env.apply(t); err != nil {
				assert.Equal(t, reason.Unavailable, rejection(t, err).Reason)
			}
		})
	}
	wg.Wait()
	assert.Zero(t, z.twoSPF)
	require.NoError(t, env.apply(t))
	assert.Len(t, spfAt(env.zones.Records("acme.com")), 1)
}

// leaseStore fails lease calls on demand.
type leaseStore struct {
	ports.DNSConnectionStore
	acquireErr, releaseErr error
}

func (l *leaseStore) AcquireDNSApplyLease(ctx context.Context, orgID model.OrgID, id model.DomainID, holder string, now time.Time, ttl time.Duration) error {
	if l.acquireErr != nil {
		return l.acquireErr
	}
	return l.DNSConnectionStore.AcquireDNSApplyLease(ctx, orgID, id, holder, now, ttl)
}

func (l *leaseStore) ReleaseDNSApplyLease(ctx context.Context, orgID model.OrgID, id model.DomainID, holder string) error {
	if l.releaseErr != nil {
		return l.releaseErr
	}
	return l.DNSConnectionStore.ReleaseDNSApplyLease(ctx, orgID, id, holder)
}

func TestApplyLeaseStoreFailures(t *testing.T) {
	t.Parallel()
	ls := &leaseStore{}
	f := newFixture(t, func(d *Deps) { ls.DNSConnectionStore = d.Connections; d.Connections = ls })
	f.connect(f.adminA, f.domA, secretToken)

	ls.acquireErr = model.ErrUnavailable
	require.ErrorIs(t, f.apply(t), model.ErrUnavailable)
	assert.Empty(t, f.zones.Records("acme.com"), "nothing is written without the lease")

	ls.acquireErr, ls.releaseErr = nil, model.ErrUnavailable
	require.NoError(t, f.apply(t))
	assert.Contains(t, f.logs.String(), "releasing the lease failed")
	assert.Equal(t, 3*f.svc.d.Timeout, f.svc.leaseTTL())
}
