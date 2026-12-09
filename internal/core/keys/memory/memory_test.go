package memory_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunKeyManagerSuite(t, func(t *testing.T) ports.KeyManager {
		t.Helper()
		k, err := memory.New(nil)
		require.NoError(t, err)
		return k
	})
}

type failingReader struct{ after int }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.after <= 0 {
		return 0, errors.New("no entropy")
	}
	n := min(len(p), r.after)
	clear(p[:n])
	r.after -= n
	return n, nil
}

func TestRandomnessFailures(t *testing.T) {
	t.Parallel()
	_, err := memory.New(&failingReader{})
	require.ErrorContains(t, err, "key encryption key")

	k, err := memory.New(&failingReader{after: 32})
	require.NoError(t, err)
	_, err = k.Encrypt(t.Context(), []byte("x"), nil)
	require.ErrorContains(t, err, "randomness")
}

func TestUnknownVersionAndCanceledContext(t *testing.T) {
	t.Parallel()
	k, err := memory.New(nil)
	require.NoError(t, err)
	ciphertext, err := k.Encrypt(t.Context(), []byte("x"), nil)
	require.NoError(t, err)
	v2 := bytes.Clone(ciphertext)
	v2[0] = 2
	_, err = k.Decrypt(t.Context(), v2, nil)
	require.ErrorIs(t, err, model.ErrInvalid)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = k.Encrypt(ctx, []byte("x"), nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = k.Decrypt(ctx, ciphertext, nil)
	require.ErrorIs(t, err, context.Canceled)
}
