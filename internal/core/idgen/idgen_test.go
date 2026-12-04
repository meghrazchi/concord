package idgen_test

import (
	"errors"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func TestNewUUID(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	g := idgen.New(clock.NewManual(now))
	seen := map[string]bool{}
	for range 1000 {
		u, err := g.NewUUID()
		require.NoError(t, err)
		assert.True(t, u.Time().Equal(now))
		require.False(t, seen[u.String()], "unique")
		seen[u.String()] = true
	}
}

func TestNewUUIDReaderError(t *testing.T) {
	t.Parallel()
	g := idgen.NewWithReader(clock.Real{}, iotest.ErrReader(errors.New("no entropy")))
	_, err := g.NewUUID()
	require.ErrorContains(t, err, "no entropy")
}
