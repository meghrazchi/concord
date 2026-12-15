package edgecert_test

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/edgecert"
)

func TestNamesThatCannotBePurposeHostsNeverReachTheCore(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore())
	for _, name := range []string{
		"acme.example", "www.acme.example", "random.example", "links.example", "links", "mta-sts.com",
		"x.links.acme.example", "linksacme.example", "links..", ".acme.example", "autoconfig",
	} {
		assert.False(t, rig.manager.Authorized(t.Context(), name), name)
	}
	assert.Zero(t, rig.core.authorizeCalls, "the edge refuses these itself")
}

func TestEveryPurposePrefixReachesTheCore(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore("mta-sts.acme.example", "links.acme.example", "autoconfig.acme.example", "autodiscover.acme.example"))
	for _, name := range []string{"mta-sts.acme.example", "links.acme.example", "autoconfig.acme.example", "autodiscover.acme.example"} {
		assert.True(t, rig.manager.Authorized(t.Context(), name), name)
	}
}

// The prefixes the edge accepts are the purposes the proto documents.
func TestPurposePrefixesMatchTheProto(t *testing.T) {
	t.Parallel()
	proto, err := os.ReadFile("../../proto/concord/core/v1/certificate.proto")
	require.NoError(t, err)
	for _, prefix := range []string{"mta-sts", "links", "autoconfig", "autodiscover"} {
		assert.Contains(t, string(proto), prefix+".<domain>", prefix)
	}
	// Any other documented "<label>.<domain>" would be a purpose the edge refuses.
	for _, line := range strings.Split(string(proto), "\n") {
		for _, word := range strings.Fields(line) {
			if label, ok := strings.CutSuffix(strings.Trim(word, ",.;()"), ".<domain>"); ok {
				assert.Contains(t, []string{"mta-sts", "links", "autoconfig", "autodiscover"}, label, "a purpose the edge does not list")
			}
		}
	}
}

func TestDecisionCacheIsBounded(t *testing.T) {
	t.Parallel()
	allowed := []string{"links.a.example", "links.b.example"}
	rig := newRigWith(t, newFakeCore(allowed...), edgecert.Config{MaxDecisions: 2})
	ctx := t.Context()
	require.True(t, rig.manager.Authorized(ctx, allowed[0]))
	require.True(t, rig.manager.Authorized(ctx, allowed[1]))

	// Full of live allowed entries: refused names are answered but not cached.
	require.False(t, rig.manager.Authorized(ctx, "links.random1.example"))
	calls := rig.core.authorizeCalls
	require.False(t, rig.manager.Authorized(ctx, "links.random1.example"))
	assert.Equal(t, calls+1, rig.core.authorizeCalls, "an uncached refusal asks again")

	// The allowed hosts stay cached.
	require.True(t, rig.manager.Authorized(ctx, allowed[0]))
	assert.Equal(t, calls+1, rig.core.authorizeCalls)

	// Expired entries make room.
	rig.clock.Advance(edgecert.DefaultAllowTTL)
	require.False(t, rig.manager.Authorized(ctx, "links.random2.example"))
	calls = rig.core.authorizeCalls
	require.False(t, rig.manager.Authorized(ctx, "links.random2.example"))
	assert.Equal(t, calls, rig.core.authorizeCalls, "now it is cached")
}

func TestCoreLookupsAreRateLimited(t *testing.T) {
	t.Parallel()
	rig := newRigWith(t, newFakeCore("links.ok.example"), edgecert.Config{LookupRate: 1, LookupBurst: 2})
	ctx := t.Context()
	for i := range 2 {
		require.False(t, rig.manager.Authorized(ctx, fmt.Sprintf("links.r%d.example", i)))
	}
	assert.Equal(t, 2, rig.core.authorizeCalls)
	assert.False(t, rig.manager.Authorized(ctx, "links.ok.example"), "over the limit: refused without asking the core")
	assert.Equal(t, 2, rig.core.authorizeCalls)

	rig.clock.Advance(2 * 1_000_000_000) // two seconds refill two tokens
	assert.True(t, rig.manager.Authorized(ctx, "links.ok.example"))
}

func TestConcurrentMissesForOneHostAskTheCoreOnce(t *testing.T) {
	t.Parallel()
	rig := newRig(t, newFakeCore("links.acme.example"))
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.True(t, rig.manager.Authorized(t.Context(), "links.acme.example"))
		}()
	}
	wg.Wait()
	// Every caller either joined the one lookup or read its cached answer.
	assert.Equal(t, 1, rig.core.authorizeCalls)
}
