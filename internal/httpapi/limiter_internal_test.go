package httpapi

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLimiterBoundedKeys(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	keyLimiter := newLimiter(RateLimit{Rate: 1, Burst: 2}, func() time.Time { return now })
	for i := range maxLimiterKeys {
		require.True(t, keyLimiter.allow("k"+strconv.Itoa(i)).allowed)
	}
	// Table full of partially drained buckets: new keys share the overflow bucket.
	require.True(t, keyLimiter.allow("extra-1").allowed)
	require.True(t, keyLimiter.allow("extra-2").allowed)
	assert.False(t, keyLimiter.allow("extra-3").allowed)
	assert.Len(t, keyLimiter.buckets, maxLimiterKeys+1) // plus the overflow bucket

	// After everything refilled, a sweep reclaims the table.
	now = now.Add(time.Hour)
	assert.True(t, keyLimiter.allow("fresh").allowed)
	assert.Len(t, keyLimiter.buckets, 1)
}

func TestEnumName(t *testing.T) {
	t.Parallel()
	assert.Empty(t, enumName("DOMAIN_STATUS_UNSPECIFIED", "DOMAIN_STATUS_"))
	assert.Equal(t, "active", enumName("DOMAIN_STATUS_ACTIVE", "DOMAIN_STATUS_"))
	assert.Equal(t, "all", streamName(0))
	assert.Empty(t, reasonTitle(""))
	assert.Equal(t, "Not found", reasonTitle("NOT_FOUND"))
}

func FuzzDecodeJSON(f *testing.F) {
	for _, s := range []string{`{}`, `{"name":"x"}`, `{"name":"x"}{}`, ``, `[`, `{"name":1}`, `{"bogus":1}`, "\x00"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		var in createDomainRequest
		r := newTestRequest(body)
		w := newTestRecorder()
		ok := decodeJSON(w, r, &in)
		if !ok {
			assert.GreaterOrEqual(t, w.code, 400)
			assert.Less(t, w.code, 500)
		}
	})
}

func FuzzValidEmailParam(f *testing.F) {
	for _, s := range []string{"a@b.co", "", "@", "a@@b", "a b@c", "\x7f@x"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { _ = validEmailParam(s) })
}
