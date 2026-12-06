package porttest

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// KeyManagerFactory returns a key manager with its own key encryption key:
// two calls must yield managers that cannot decrypt each other's ciphertexts.
type KeyManagerFactory func(t *testing.T) ports.KeyManager

// RunKeyManagerSuite checks ports.KeyManager.
func RunKeyManagerSuite(t *testing.T, newKeys KeyManagerFactory) {
	t.Helper()
	secret := []byte("-----BEGIN PRIVATE KEY----- test material, not a real key")
	aad := []byte("org_a||dom_1")

	t.Run("plaintext limit", func(t *testing.T) {
		k := newKeys(t)
		_, err := k.Encrypt(t.Context(), make([]byte, ports.MaxKeyPlaintextBytes+1), aad)
		require.ErrorIs(t, err, model.ErrInvalid, "a plaintext above the limit is refused")
		_, err = k.Encrypt(t.Context(), make([]byte, ports.MaxKeyPlaintextBytes), aad)
		require.NoError(t, err, "the limit itself is accepted")
	})

	t.Run("round trip", func(t *testing.T) {
		k := newKeys(t)
		ctx := t.Context()
		for _, plaintext := range [][]byte{secret, {}, bytes.Repeat([]byte{0xAB}, 64<<10)} {
			ct, err := k.Encrypt(ctx, plaintext, aad)
			require.NoError(t, err)
			assert.False(t, bytes.Contains(ct, secret), "the plaintext is not visible")
			got, err := k.Decrypt(ctx, ct, aad)
			require.NoError(t, err)
			assert.Equal(t, plaintext, got)
		}
		ct, err := k.Encrypt(ctx, secret, nil)
		require.NoError(t, err)
		got, err := k.Decrypt(ctx, ct, nil)
		require.NoError(t, err)
		assert.Equal(t, secret, got, "associated data may be empty")
	})

	t.Run("ciphertexts are randomized", func(t *testing.T) {
		k := newKeys(t)
		a, err := k.Encrypt(t.Context(), secret, aad)
		require.NoError(t, err)
		b, err := k.Encrypt(t.Context(), secret, aad)
		require.NoError(t, err)
		assert.NotEqual(t, a, b)
	})

	t.Run("associated data mismatch is ErrInvalid", func(t *testing.T) {
		k := newKeys(t)
		ctx := t.Context()
		ct, err := k.Encrypt(ctx, secret, aad)
		require.NoError(t, err)
		for _, other := range [][]byte{[]byte("org_b||dom_1"), []byte("org_a||dom_2"), nil} {
			_, err = k.Decrypt(ctx, ct, other)
			require.ErrorIs(t, err, model.ErrInvalid, "%q", other)
		}
	})

	t.Run("corrupt ciphertext is ErrInvalid", func(t *testing.T) {
		k := newKeys(t)
		ctx := t.Context()
		ct, err := k.Encrypt(ctx, secret, aad)
		require.NoError(t, err)
		for i := range ct {
			flipped := bytes.Clone(ct)
			flipped[i] ^= 0x01
			_, err = k.Decrypt(ctx, flipped, aad)
			require.ErrorIs(t, err, model.ErrInvalid, "bit flip at byte %d", i)
		}
		for _, bad := range [][]byte{nil, {}, ct[:len(ct)-1], ct[:1]} {
			_, err = k.Decrypt(ctx, bad, aad)
			require.ErrorIs(t, err, model.ErrInvalid)
		}
	})

	t.Run("another key cannot decrypt", func(t *testing.T) {
		ct, err := newKeys(t).Encrypt(t.Context(), secret, aad)
		require.NoError(t, err)
		_, err = newKeys(t).Decrypt(t.Context(), ct, aad)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
