package memory_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contentscore/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunContentScorerSuite(t, func(*testing.T) ports.ContentScorer { return memory.New(porttest.ContentScorerLimit) })
}

func TestSetAndFail(t *testing.T) {
	t.Parallel()
	scorer := memory.New(0)
	res, err := scorer.Score(t.Context(), []byte("x"))
	require.NoError(t, err)
	assert.Zero(t, res.Score)

	syms := make([]string, 0, model.MaxContentSymbols+2)
	for i := range model.MaxContentSymbols + 2 {
		syms = append(syms, string(rune('Z'-i)))
	}
	scorer.Set(ports.ContentScore{Score: 7.5, Symbols: syms})
	res, err = scorer.Score(t.Context(), make([]byte, 1<<20))
	require.NoError(t, err, "no size limit")
	assert.InDelta(t, 7.5, res.Score, 0)
	assert.Len(t, res.Symbols, model.MaxContentSymbols)
	assert.Equal(t, "E", res.Symbols[0], "sorted, then bounded")

	boom := errors.New("boom")
	scorer.Fail(boom)
	_, err = scorer.Score(t.Context(), []byte("x"))
	require.ErrorIs(t, err, boom)
	scorer.Fail(nil)
	_, err = scorer.Score(t.Context(), []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, 4, scorer.Calls())
}
