package tracking

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// seal builds a token around an arbitrary payload with a real key, so the
// checks behind the authentication can be reached.
func seal(t *testing.T, codec *Codec, payload []byte) string {
	t.Helper()
	k := codec.keys[0]
	h := hmac.New(sha256.New, k.iv)
	h.Write([]byte{version})
	h.Write(payload)
	iv := h.Sum(nil)[:ivBytes]
	raw := append([]byte{version}, iv...)
	raw = k.aead.Seal(raw, iv, payload, additionalData())
	return encoding.EncodeToString(raw)
}

func payload(kind Kind, url string, declaredLen int) []byte {
	out := []byte{byte(kind)}
	out = append(out, make([]byte, 32)...)
	out = append(out, 0)
	out = binary.BigEndian.AppendUint16(out, 0)
	out = binary.BigEndian.AppendUint32(out, uint32(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Unix()))
	out = binary.BigEndian.AppendUint16(out, uint16(declaredLen))
	return append(out, url...)
}

// TestAuthenticPayloadsStillHaveToMakeSense: a payload sealed with a real
// key but malformed is refused like a forged token.
func TestAuthenticPayloadsStillHaveToMakeSense(t *testing.T) {
	t.Parallel()
	codec, err := New([]byte("tracking-secret-A-0123456789abcdef-0123"))
	require.NoError(t, err)
	valid := "https://shop.acme.test/x"

	_, err = codec.Decode(seal(t, codec, payload(KindClick, valid, len(valid))))
	require.NoError(t, err, "the helper builds a payload the codec accepts")

	for name, p := range map[string][]byte{
		"length mismatch":     payload(KindClick, valid, len(valid)+1),
		"length too short":    payload(KindClick, valid, 3),
		"unknown kind":        payload(7, valid, len(valid)),
		"click with bad url":  payload(KindClick, "javascript:x", len("javascript:x")),
		"click without url":   payload(KindClick, "", 0),
		"open with url":       payload(KindOpen, valid, len(valid)),
		"too short for a url": {byte(KindOpen), 1, 2},
		"empty":               {},
	} {
		_, err := codec.Decode(seal(t, codec, p))
		assert.ErrorIs(t, err, ErrInvalid, name)
	}
}

func TestDecodeWithoutKeys(t *testing.T) {
	t.Parallel()
	_, err := (&Codec{}).Decode("AAAA")
	assert.ErrorIs(t, err, model.ErrInvalid)
}
