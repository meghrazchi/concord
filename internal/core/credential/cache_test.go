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
	c := newCache(time.Minute, 2)
	k := func(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }
	p := func(id string) model.Principal {
		return model.Principal{OrgID: "org", CredentialID: model.CredentialID(id)}
	}

	c.put(k("a"), p("a"), epoch)
	c.put(k("b"), p("b"), epoch)
	c.put(k("c"), p("c"), epoch.Add(time.Second))
	assert.Equal(t, 2, c.len(), "the cache never exceeds its bound")
	_, ok := c.get(k("c"), epoch.Add(time.Second))
	assert.True(t, ok)

	c.put(k("c2"), p("c"), epoch.Add(time.Second))
	_, ok = c.get(k("c"), epoch.Add(time.Second))
	assert.False(t, ok, "a credential has at most one cached key")

	c.invalidate("c")
	_, ok = c.get(k("c2"), epoch)
	assert.False(t, ok)
	c.invalidate("missing")

	c = newCache(time.Minute, 2)
	c.put(k("a"), p("a"), epoch)
	c.put(k("b"), p("b"), epoch.Add(2*time.Minute))
	c.put(k("x"), p("x"), epoch.Add(2*time.Minute))
	_, ok = c.get(k("b"), epoch.Add(2*time.Minute))
	assert.True(t, ok, "expired entries are evicted first")
	_, ok = c.get(k("x"), epoch.Add(3*time.Minute))
	assert.False(t, ok, "entries expire")

	off := newCache(0, 10)
	off.put(k("a"), p("a"), epoch)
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
