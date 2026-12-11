package oauth

import (
	"crypto/sha256"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// cache keeps recently authenticated access tokens so a busy MCP session
// does not read the database on every tool call. Entries live at most
// CacheTTL and never past their token. A revocation, a grant or client
// ending, or an organization suspension evicts the entries here at once and,
// through the invalidation bus, on every other replica (invalidation.go).
//
// While the invalidation subscription is down (setDegraded) entries are
// served for at most degradedTTL after they were cached (never, when it is
// not positive), because an invalidation published meanwhile cannot reach
// this replica.
//
// A lookup that started before an invalidation must not repopulate the
// cache with what it read: put is ignored when the generation moved since
// the caller's generation() read.
type cache struct {
	ttl         time.Duration
	degradedTTL time.Duration
	size        int

	mu       sync.Mutex
	gen      uint64
	degraded bool
	entries  map[cacheKey]cacheEntry
}

// cacheKey is the keyed digest of a presented access token (Service.cacheKey).
type cacheKey [sha256.Size]byte

type cacheEntry struct {
	principal model.Principal
	clientID  model.OAuthClientID
	resource  string
	cachedAt  time.Time
	expires   time.Time
}

func newCache(ttl, degradedTTL time.Duration, size int) *cache {
	return &cache{ttl: ttl, degradedTTL: degradedTTL, size: size, entries: make(map[cacheKey]cacheEntry)}
}

func (c *cache) enabled() bool { return c.ttl > 0 && c.size > 0 }

func (c *cache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func (c *cache) get(key cacheKey, now time.Time) (cacheEntry, bool) {
	if !c.enabled() {
		return cacheEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return cacheEntry{}, false
	}
	if !now.Before(e.expires) || (c.degraded && !now.Before(e.cachedAt.Add(c.degradedTTL))) {
		delete(c.entries, key)
		return cacheEntry{}, false
	}
	return e, true
}

func (c *cache) put(key cacheKey, entry cacheEntry, now time.Time, gen uint64) {
	if !c.enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if gen != c.gen {
		return
	}
	if len(c.entries) >= c.size {
		c.evict(now)
	}
	if len(c.entries) >= c.size {
		return
	}
	c.entries[key] = entry
}

// evict drops expired entries and, if the cache is still full, half of the
// rest. Callers hold mu. Eviction is O(n) but runs at most once per size/2
// insertions.
func (c *cache) evict(now time.Time) {
	for k := range c.entries {
		if !now.Before(c.entries[k].expires) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) < c.size {
		return
	}
	n := len(c.entries) / 2
	for k := range c.entries {
		if n == 0 {
			break
		}
		delete(c.entries, k)
		n--
	}
}

func (c *cache) invalidateKey(key cacheKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	delete(c.entries, key)
}

// invalidateGrant drops every entry of a grant and returns how many.
func (c *cache) invalidateGrant(id model.OAuthGrantID) int {
	return c.invalidateWhere(id != "", func(e cacheEntry) bool { return e.principal.GrantID == id })
}

// invalidateClient drops every entry issued to a client and returns how many.
func (c *cache) invalidateClient(id model.OAuthClientID) int {
	return c.invalidateWhere(id != "", func(e cacheEntry) bool { return e.clientID == id })
}

// invalidateOrg drops every entry acting in an organization and returns how
// many.
func (c *cache) invalidateOrg(id model.OrgID) int {
	return c.invalidateWhere(id != "", func(e cacheEntry) bool { return e.principal.OrgID == id })
}

// invalidateWhere counts as an invalidation even when nothing matches, so a
// lookup that raced it is not cached. A scan is fine: the cache is bounded
// and invalidations are rare.
func (c *cache) invalidateWhere(named bool, matches func(cacheEntry) bool) int {
	if !named {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	dropped := 0
	for k := range c.entries {
		if matches(c.entries[k]) {
			delete(c.entries, k)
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
}

// setDegraded switches between the normal TTL and the short one used while
// invalidations cannot be received.
func (c *cache) setDegraded(degraded bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.degraded = degraded
}
