package unsubscribe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecodeRejectsUnknownStream seals a payload whose stream code no
// Encode produces: authenticated but meaningless, so it is invalid.
func TestDecodeRejectsUnknownStream(t *testing.T) {
	t.Parallel()
	codec, err := New([]byte("internal-unsubscribe-secret-0000000000"))
	require.NoError(t, err)
	payload := make([]byte, payloadBytes)
	payload[33] = 9
	k := codec.keys[0]
	h := hmac.New(sha256.New, k.iv)
	h.Write(payload)
	iv := h.Sum(nil)[:ivBytes]
	raw := append([]byte{version}, iv...)
	raw = k.aead.Seal(raw, iv, payload, additionalData())
	_, err = codec.Decode(base64.RawURLEncoding.EncodeToString(raw))
	require.ErrorIs(t, err, ErrInvalid)

	raw[0] = version + 1
	_, err = codec.Decode(base64.RawURLEncoding.EncodeToString(raw))
	require.ErrorIs(t, err, ErrInvalid, "an unknown version is invalid")
}
