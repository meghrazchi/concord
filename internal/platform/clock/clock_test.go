package clock_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

var _ clock.Clock = clock.Real{}

func TestReal(t *testing.T) {
	t.Parallel()
	before := time.Now()
	got := clock.Real{}.Now()
	assert.Equal(t, time.UTC, got.Location())
	assert.False(t, got.Before(before.Add(-time.Second)))
}

func TestManual(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	manual := clock.NewManual(start)
	assert.True(t, manual.Now().Equal(start))
	assert.Equal(t, time.UTC, manual.Now().Location())

	got := manual.Advance(90 * time.Second)
	assert.True(t, got.Equal(start.Add(90*time.Second)))
	assert.True(t, manual.Now().Equal(got))

	manual.Advance(-30 * time.Second)
	assert.True(t, manual.Now().Equal(start.Add(60*time.Second)))

	later := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	manual.Set(later)
	assert.True(t, manual.Now().Equal(later))
}

func TestManualConcurrent(t *testing.T) {
	t.Parallel()
	m := clock.NewManual(time.Unix(0, 0))
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			m.Advance(time.Second)
			_ = m.Now()
		})
	}
	wg.Wait()
	assert.Equal(t, int64(50), m.Now().Unix())
}

func TestFunc(t *testing.T) {
	t.Parallel()
	fixed := time.Unix(42, 0).UTC()
	var c clock.Clock = clock.Func(func() time.Time { return fixed })
	assert.Equal(t, fixed, c.Now())
}
