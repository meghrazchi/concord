package credential

import (
	"crypto/sha256"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// cache is a bounded positive cache: keyed digest of the full presented key
// -> principal. Only successful authentications are cached, so a wrong secret
// always pays the full verification.
//
// While the invalidation subscription is down (setDegraded) entries are
// served for at most degradedTTL after they were cached (never, when it is
// not positive), because a revocation published meanwhile cannot reach this
// replica.
type cache struct {
	mu          sync.Mutex
	ttl         time.Duration
	degradedTTL time.Duration
	degraded    bool
	max         int
	entries     map[[sha256.Size]byte]cacheEntry
	byCred      map[model.CredentialID][sha256.Size]byte
	// gen counts invalidations. Authenticate reads it before loading a
	// credential and put refuses the entry when an invalidation happened in
	// between, so a load that raced a revocation is never cached.
	gen uint64
}

type cacheEntry struct {
	principal model.Principal
	cachedAt  time.Time
	expires   time.Time
}

func newCache(ttl, degradedTTL time.Duration, maxEntries int) *cache {
	return &cache{
		ttl:         ttl,
		degradedTTL: degradedTTL,
		max:         maxEntries,
		entries:     make(map[[sha256.Size]byte]cacheEntry),
		byCred:      make(map[model.CredentialID][sha256.Size]byte),
	}
}

func (c *cache) enabled() bool { return c.ttl > 0 && c.max > 0 }

func (c *cache) get(k [sha256.Size]byte, now time.Time) (model.Principal, bool) {
	if !c.enabled() {
		return model.Principal{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[k]
	if !ok {
		return model.Principal{}, false
	}
	if !now.Before(entry.expires) {
		c.deleteLocked(k, entry.principal.CredentialID)
		return model.Principal{}, false
	}
	if c.degraded && !now.Before(entry.cachedAt.Add(c.degradedTTL)) {
		c.deleteLocked(k, entry.principal.CredentialID)
		return model.Principal{}, false
	}
	return clonePrincipal(entry.principal), true
}

// generation returns the invalidation count to pass to put.
func (c *cache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

// put caches p unless a credential was invalidated since gen was read.
func (c *cache) put(k [sha256.Size]byte, principal model.Principal, now time.Time, gen uint64) {
	if !c.enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return
	}
	if _, exists := c.entries[k]; !exists && len(c.entries) >= c.max {
		c.evictLocked(now)
	}
	if old, ok := c.byCred[principal.CredentialID]; ok && old != k {
		delete(c.entries, old)
	}
	c.entries[k] = cacheEntry{principal: clonePrincipal(principal), cachedAt: now, expires: now.Add(c.ttl)}
	c.byCred[principal.CredentialID] = k
}

// evictLocked drops expired entries, then arbitrary ones until there is room.
func (c *cache) evictLocked(now time.Time) {
	for k := range c.entries {
		if !now.Before(c.entries[k].expires) {
			c.deleteLocked(k, c.entries[k].principal.CredentialID)
		}
	}
	for k := range c.entries {
		if len(c.entries) < c.max {
			return
		}
		c.deleteLocked(k, c.entries[k].principal.CredentialID)
	}
}

func (c *cache) deleteLocked(k [sha256.Size]byte, id model.CredentialID) {
	delete(c.entries, k)
	if c.byCred[id] == k {
		delete(c.byCred, id)
	}
}

// invalidate removes the cached principal of a credential and returns how
// many entries it dropped (0 or 1).
func (c *cache) invalidate(id model.CredentialID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	k, ok := c.byCred[id]
	if !ok {
		return 0
	}
	c.deleteLocked(k, id)
	return 1
}

// invalidateOrg removes every cached principal of an organization and
// returns how many entries it dropped.
func (c *cache) invalidateOrg(orgID model.OrgID) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	dropped := 0
	for k := range c.entries {
		if c.entries[k].principal.OrgID == orgID {
			c.deleteLocked(k, c.entries[k].principal.CredentialID)
			dropped++
		}
	}
	return dropped
}

// clear removes every entry and counts as an invalidation. It is used when
// invalidations may have been missed.
func (c *cache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	clear(c.entries)
	clear(c.byCred)
}

// setDegraded switches between the normal TTL and the short one used while
// invalidations cannot be received.
func (c *cache) setDegraded(degraded bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.degraded = degraded
}

func (c *cache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func clonePrincipal(p model.Principal) model.Principal {
	p.Scopes = append([]model.Scope(nil), p.Scopes...)
	return p
}

// toucher throttles TouchCredential to once per interval per credential.
type toucher struct {
	mu       sync.Mutex
	interval time.Duration
	max      int
	last     map[model.CredentialID]time.Time
}

func newToucher(interval time.Duration, maxEntries int) *toucher {
	return &toucher{interval: interval, max: maxEntries, last: make(map[model.CredentialID]time.Time)}
}

// due reports whether the credential should be touched at now and, if so,
// records the touch.
func (t *toucher) due(id model.CredentialID, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, ok := t.last[id]; ok && now.Sub(last) < t.interval {
		return false
	}
	if len(t.last) >= t.max {
		clear(t.last)
	}
	t.last[id] = now
	return true
}
