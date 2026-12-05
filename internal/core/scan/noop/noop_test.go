package noop_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/scan/noop"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestScan(t *testing.T) {
	t.Parallel()
	res, err := noop.New().Scan(t.Context(), strings.NewReader("anything"))
	require.NoError(t, err)
	assert.True(t, res.Clean)

	_, err = noop.New().Scan(t.Context(), failingReader{})
	require.Error(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = noop.New().Scan(ctx, strings.NewReader(""))
	require.ErrorIs(t, err, context.Canceled)
}
