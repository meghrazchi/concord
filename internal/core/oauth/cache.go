package oauth

import (
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// cache keeps recently authenticated access tokens so a busy MCP session
// does not read the database on every tool call. Entries live at most
// CacheTTL and never past their token. Revocations through this process
// drop entries at once; revocations on another replica take effect within
// CacheTTL (documented in docs/MCP_AND_TOOLS.md).
//
// A lookup that started before an invalidation must not repopulate the
// cache with what it read: put is ignored when the generation moved since
// the caller's generation() read.
type cache struct {
	ttl  time.Duration
	size int

	mu      sync.Mutex
	gen     uint64
	entries map[string]cacheEntry
}

type cacheEntry struct {
	p        model.Principal
	resource string
	expires  time.Time
}

func newCache(ttl time.Duration, size int) *cache {
	return &cache{ttl: ttl, size: size, entries: make(map[string]cacheEntry)}
}

func (c *cache) enabled() bool { return c.ttl > 0 && c.size > 0 }

func (c *cache) generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gen
}

func (c *cache) get(hash []byte, now time.Time) (model.Principal, string, bool) {
	if !c.enabled() {
		return model.Principal{}, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[string(hash)]
	if !ok {
		return model.Principal{}, "", false
	}
	if !now.Before(e.expires) {
		delete(c.entries, string(hash))
		return model.Principal{}, "", false
	}
	return e.p, e.resource, true
}

func (c *cache) put(hash []byte, principal model.Principal, resource string, now, expires time.Time, gen uint64) {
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
	c.entries[string(hash)] = cacheEntry{p: principal, resource: resource, expires: expires}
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

func (c *cache) invalidateHash(hash []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	delete(c.entries, string(hash))
}

func (c *cache) invalidateGrant(id model.OAuthGrantID) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for k := range c.entries {
		if c.entries[k].p.GrantID == id {
			delete(c.entries, k)
		}
	}
}
