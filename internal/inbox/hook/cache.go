package hook

import (
	"sync"
	"time"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// cache remembers what a recipient resolved to for a short time, so a
// burst of RCPT commands does not become a burst of core calls. It holds
// only the kind: never a route's URL or signing secret.
type cache struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	clock clock.Clock
	items map[string]cacheEntry
}

type cacheEntry struct {
	kind    corev1.RecipientKind
	expires time.Time
}

func newCache(maxItems int, ttl time.Duration, c clock.Clock) *cache {
	return &cache{max: maxItems, ttl: ttl, clock: c, items: map[string]cacheEntry{}}
}

func (c *cache) get(key string) (corev1.RecipientKind, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return 0, false
	}
	if !c.clock.Now().Before(e.expires) {
		delete(c.items, key)
		return 0, false
	}
	return e.kind, true
}

func (c *cache) put(key string, k corev1.RecipientKind) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.Now()
	if len(c.items) >= c.max {
		for k, e := range c.items {
			if !now.Before(e.expires) {
				delete(c.items, k)
			}
		}
		for k := range c.items {
			if len(c.items) < c.max {
				break
			}
			delete(c.items, k)
		}
	}
	c.items[key] = cacheEntry{kind: k, expires: now.Add(c.ttl)}
}
