package postgres

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// uuid7 returns a new UUIDv7.
func uuid7(t *testing.T) model.UUID {
	t.Helper()
	u, err := model.NewUUIDv7(time.Now(), rand.Reader)
	require.NoError(t, err)
	return u
}
