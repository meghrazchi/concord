package credential

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestCacheBoundsAndInvalidation(t *testing.T) {
	t.Parallel()
	principalCache := newCache(time.Minute, time.Second, 2)
	k := func(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }
	principalFor := func(id string) model.Principal {
		return model.Principal{OrgID: "org", CredentialID: model.CredentialID(id)}
	}

	principalCache.put(k("a"), principalFor("a"), epoch, principalCache.generation())
	principalCache.put(k("b"), principalFor("b"), epoch, principalCache.generation())
	principalCache.put(k("c"), principalFor("c"), epoch.Add(time.Second), principalCache.generation())
	assert.Equal(t, 2, principalCache.len(), "the cache never exceeds its bound")
	_, ok := principalCache.get(k("c"), epoch.Add(time.Second))
	assert.True(t, ok)

	principalCache.put(k("c2"), principalFor("c"), epoch.Add(time.Second), principalCache.generation())
	_, ok = principalCache.get(k("c"), epoch.Add(time.Second))
	assert.False(t, ok, "a credential has at most one cached key")

	principalCache.invalidate("c")
	_, ok = principalCache.get(k("c2"), epoch)
	assert.False(t, ok)
	principalCache.invalidate("missing")

	principalCache = newCache(time.Minute, time.Second, 2)
	principalCache.put(k("a"), principalFor("a"), epoch, principalCache.generation())
	principalCache.put(k("b"), principalFor("b"), epoch.Add(2*time.Minute), principalCache.generation())
	principalCache.put(k("x"), principalFor("x"), epoch.Add(2*time.Minute), principalCache.generation())
	_, ok = principalCache.get(k("b"), epoch.Add(2*time.Minute))
	assert.True(t, ok, "expired entries are evicted first")
	_, ok = principalCache.get(k("x"), epoch.Add(3*time.Minute))
	assert.False(t, ok, "entries expire")

	off := newCache(0, time.Second, 10)
	off.put(k("a"), principalFor("a"), epoch, off.generation())
	_, ok = off.get(k("a"), epoch)
	assert.False(t, ok)
}

func TestToucherBound(t *testing.T) {
	t.Parallel()
	tc := newToucher(time.Minute, 1)
	assert.True(t, tc.due("a", epoch))
	assert.False(t, tc.due("a", epoch.Add(time.Second)))
	assert.True(t, tc.due("b", epoch), "a full map is cleared")
	assert.True(t, tc.due("a", epoch.Add(time.Second)))
}

// TestCacheRefusesLoadsThatRacedARevocation checks that an authentication
// that loaded its credential before a revocation committed cannot cache the
// principal after the revocation invalidated the cache.
func TestCacheRefusesLoadsThatRacedARevocation(t *testing.T) {
	t.Parallel()
	principalCache := newCache(time.Minute, time.Second, 10)
	k := sha256.Sum256([]byte("key"))
	p := model.Principal{OrgID: "org", CredentialID: "cred"}

	gen := principalCache.generation() // Authenticate reads the generation, then loads.
	principalCache.invalidate("cred")  // Revoke commits and invalidates meanwhile.
	principalCache.put(k, p, epoch, gen)
	_, ok := principalCache.get(k, epoch)
	assert.False(t, ok, "the stale principal is not cached")

	principalCache.put(k, p, epoch, principalCache.generation())
	_, ok = principalCache.get(k, epoch)
	assert.True(t, ok, "a load after the invalidation is cached")
}
