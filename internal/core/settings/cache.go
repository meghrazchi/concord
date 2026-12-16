package settings

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// DefaultCacheTTL is how long a replica keeps an organization's resolved
// inputs. A change made on this replica drops them at once; a change made
// on another replica reaches this one within the TTL (the same bound as the
// credential cache when its invalidation message is lost).
const DefaultCacheTTL = 30 * time.Second

// maxCachedOrganizations bounds the cache: when it is full it is emptied,
// and the next reads reload what they need.
const maxCachedOrganizations = 10_000

// orgSnapshot is what the stores hold for one organization: its own values
// and its staff overrides, as canonical text.
type orgSnapshot struct {
	values    map[string]string
	overrides map[string]model.SettingOverride
	loadedAt  time.Time
}

// platformSnapshot is the platform values.
type platformSnapshot struct {
	values   map[string]string
	loadedAt time.Time
}

// cache keeps the snapshots per replica. A snapshot loaded while a change
// was being made is not kept (generation), so a reader never re-caches the
// value a writer has just replaced.
type cache struct {
	ttl time.Duration

	mu       sync.RWMutex
	orgs     map[model.OrgID]orgSnapshot
	platform *platformSnapshot

	generation atomic.Uint64
}

func newCache(ttl time.Duration) *cache {
	return &cache{ttl: ttl, orgs: map[model.OrgID]orgSnapshot{}}
}

func (c *cache) org(id model.OrgID, now time.Time) (orgSnapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	snapshot, ok := c.orgs[id]
	return snapshot, ok && now.Sub(snapshot.loadedAt) < c.ttl
}

func (c *cache) putOrg(id model.OrgID, snapshot orgSnapshot, loadedAtGeneration uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation.Load() != loadedAtGeneration {
		return
	}
	if len(c.orgs) >= maxCachedOrganizations {
		clear(c.orgs)
	}
	c.orgs[id] = snapshot
}

func (c *cache) platformSnapshot(now time.Time) (platformSnapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.platform == nil || now.Sub(c.platform.loadedAt) >= c.ttl {
		return platformSnapshot{}, false
	}
	return *c.platform, true
}

func (c *cache) putPlatform(snapshot platformSnapshot, loadedAtGeneration uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generation.Load() == loadedAtGeneration {
		c.platform = &snapshot
	}
}

// invalidateOrg forgets one organization's snapshot.
func (c *cache) invalidateOrg(id model.OrgID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation.Add(1)
	delete(c.orgs, id)
}

// invalidatePlatform forgets the platform values, and every organization's
// snapshot is unaffected (it holds no platform value).
func (c *cache) invalidatePlatform() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation.Add(1)
	c.platform = nil
}
