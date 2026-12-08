package porttest

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ContentScorerLimit is the size limit a ContentScorerFactory must
// configure.
const ContentScorerLimit = 1024

// ContentScorerFactory returns a scorer that accepts content up to
// ContentScorerLimit bytes and can reach its backend.
type ContentScorerFactory func(t *testing.T) ports.ContentScorer

// RunContentScorerSuite checks ports.ContentScorer.
func RunContentScorerSuite(t *testing.T, newScorer ContentScorerFactory) {
	t.Helper()
	msg := []byte("From: a@acme.example\r\nTo: b@example.org\r\nSubject: hi\r\n\r\nhello\r\n")

	t.Run("scores a message", func(t *testing.T) {
		t.Parallel()
		res, err := newScorer(t).Score(t.Context(), msg)
		require.NoError(t, err)
		assert.False(t, math.IsNaN(res.Score) || math.IsInf(res.Score, 0))
		assert.LessOrEqual(t, len(res.Symbols), model.MaxContentSymbols)
		assert.True(t, slices.IsSorted(res.Symbols), "symbols are sorted")
	})
	t.Run("refuses content above the limit", func(t *testing.T) {
		t.Parallel()
		big := append(slices.Clone(msg), strings.Repeat("x", ContentScorerLimit)...)
		_, err := newScorer(t).Score(t.Context(), big)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
	t.Run("a canceled request is unavailable", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := newScorer(t).Score(ctx, msg)
		require.ErrorIs(t, err, model.ErrUnavailable)
	})
}
