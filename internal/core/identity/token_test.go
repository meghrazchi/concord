package identity

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestTokenRoundTrip(t *testing.T) {
	t.Parallel()
	for _, k := range []Kind{KindSession, KindVerifyEmail, KindResetPass, KindMFALogin, KindInvitation} {
		tok, hash, err := NewToken(k, rand.Reader)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(tok, string(k)))
		assert.Len(t, tok, len(k)+tokenEncodedLen)
		assert.Len(t, hash, model.TokenHashLen)
		got, err := ParseToken(k, tok)
		require.NoError(t, err)
		assert.Equal(t, hash, got)
	}
}

func TestTokenHashIsSHA256OfRandomBytes(t *testing.T) {
	t.Parallel()
	raw := bytes.Repeat([]byte{7}, tokenRandomBytes)
	tok, hash, err := NewToken(KindSession, bytes.NewReader(raw))
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	assert.Equal(t, sum[:], hash)
	assert.NotContains(t, tok, hex.EncodeToString(hash), "the stored hash is not in the token")
}

func TestParseTokenRejects(t *testing.T) {
	t.Parallel()
	good, _, err := NewToken(KindSession, rand.Reader)
	require.NoError(t, err)
	body := strings.TrimPrefix(good, string(KindSession))
	cases := map[string]string{
		"empty":         "",
		"other kind":    string(KindResetPass) + body,
		"no prefix":     body,
		"short":         good[:len(good)-1],
		"long":          good + "A",
		"bad alphabet":  string(KindSession) + strings.Repeat("+", tokenEncodedLen),
		"padding":       string(KindSession) + body[:tokenEncodedLen-1] + "=",
		"non canonical": string(KindSession) + body[:tokenEncodedLen-1] + "B", // last char carries 2 unused bits
		"whitespace":    " " + good,
	}
	for name, s := range cases {
		_, err := ParseToken(KindSession, s)
		require.ErrorIs(t, err, model.ErrInvalid, name)
		assert.NotContains(t, err.Error(), body, "%s: the error never echoes the token", name)
	}
	_, _, err = NewToken(KindSession, emptyRand{})
	require.Error(t, err)
}

func TestRecoveryCodes(t *testing.T) {
	t.Parallel()
	code, hash, err := newRecoveryCode(rand.Reader)
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-hjkmnp-tv-z]{5}-[0-9a-hjkmnp-tv-z]{5}$`, code)
	for _, variant := range []string{code, strings.ToUpper(code), strings.ReplaceAll(code, "-", ""), " " + code + " "} {
		h, err := ParseRecoveryCode(variant)
		require.NoError(t, err, variant)
		assert.Equal(t, hash, h)
	}
	a, err := ParseRecoveryCode("0000011111")
	require.NoError(t, err)
	b, err := ParseRecoveryCode("ooooo-iiiil")
	require.NoError(t, err)
	assert.Equal(t, a, b, "Crockford reads O as 0 and I, L as 1")

	for _, bad := range []string{"", "abc", "0000011111x", "00000-1111u", strings.Repeat("0", 40), "00000_11111"} {
		_, err := ParseRecoveryCode(bad)
		require.ErrorIs(t, err, model.ErrInvalid, bad)
	}
	_, _, err = newRecoveryCode(emptyRand{})
	require.Error(t, err)
}

// RFC 6238 Appendix B test vectors (SHA-1, truncated to 6 digits).
func TestTOTPVectors(t *testing.T) {
	t.Parallel()
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037",
	} {
		assert.Equal(t, want, totpCode(secret, totpStep(time.Unix(unix, 0))), unix)
	}
}

func TestVerifyTOTP(t *testing.T) {
	t.Parallel()
	secret := []byte("12345678901234567890")
	now := time.Unix(1234567890, 0)
	cur := totpStep(now)
	for d := int64(-1); d <= 1; d++ {
		step, ok := verifyTOTP(secret, totpCode(secret, cur+d), now, 0)
		assert.True(t, ok, d)
		assert.Equal(t, cur+d, step)
	}
	_, ok := verifyTOTP(secret, totpCode(secret, cur+2), now, 0)
	assert.False(t, ok, "outside the window")
	_, ok = verifyTOTP(secret, totpCode(secret, cur-2), now, 0)
	assert.False(t, ok)
	_, ok = verifyTOTP(secret, totpCode(secret, cur), now, cur)
	assert.False(t, ok, "replay of the last accepted step")
	_, ok = verifyTOTP(secret, "12345", now, 0)
	assert.False(t, ok)
	_, ok = verifyTOTP(secret, "abcdef", now, 0)
	assert.False(t, ok)

	s, err := newTOTPSecret(rand.Reader)
	require.NoError(t, err)
	assert.Len(t, s, totpSecretBytes)
	_, err = newTOTPSecret(emptyRand{})
	require.Error(t, err)

	uri := totpURI("Concord", "a@example.com", secret)
	assert.Contains(t, uri, "otpauth://totp/Concord:a@example.com?")
	assert.Contains(t, uri, "secret="+totpEncoding.EncodeToString(secret))
	assert.Contains(t, uri, "issuer=Concord")
}

func FuzzParseToken(f *testing.F) {
	good, _, err := NewToken(KindSession, bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
	if err != nil {
		f.Fatal(err)
	}
	for _, s := range []string{good, "", "cses_", good + "=", strings.ToUpper(good), "crst_" + good[5:]} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		h, err := ParseToken(KindSession, s)
		if err != nil {
			return
		}
		if len(h) != model.TokenHashLen || !strings.HasPrefix(s, string(KindSession)) {
			t.Fatalf("accepted %q", s)
		}
		raw, derr := tokenEncoding.DecodeString(s[len(KindSession):])
		if derr != nil || tokenEncoding.EncodeToString(raw) != s[len(KindSession):] {
			t.Fatalf("non-canonical %q accepted", s)
		}
	})
}

func FuzzParseRecoveryCode(f *testing.F) {
	for _, s := range []string{"abcde-fghjk", "", "ooooo-iiiil", "00000_11111", "-----------"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		h, err := ParseRecoveryCode(s)
		if err != nil {
			return
		}
		if len(h) != model.TokenHashLen {
			t.Fatalf("hash length %d", len(h))
		}
	})
}
