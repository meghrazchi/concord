package unsubscribe_test

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
)

var (
	secretA = []byte("test-unsubscribe-secret-a-000000000000")
	secretB = []byte("test-unsubscribe-secret-b-111111111111")
)

func ids(tb testing.TB, n byte) (model.OrgID, model.MessageID) {
	tb.Helper()
	var o, m model.UUID
	for i := range o {
		o[i], m[i] = n+byte(i), n^byte(i*7)
	}
	return model.NewOrgID(o), model.NewMessageID(m)
}

func codec(tb testing.TB, secrets ...[]byte) *unsubscribe.Codec {
	tb.Helper()
	c, err := unsubscribe.New(secrets...)
	require.NoError(tb, err)
	return c
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	tokenCodec := codec(t, secretA)
	org, msg := ids(t, 3)
	for _, tc := range []unsubscribe.Token{
		{OrgID: org, MessageID: msg, Recipient: 0, Stream: model.StreamMarketing},
		{OrgID: org, MessageID: msg, Recipient: 255, Stream: model.StreamTransactional},
		{OrgID: org, MessageID: msg, Recipient: 49, Stream: model.StreamMarketing},
	} {
		tok, err := tokenCodec.Encode(tc)
		require.NoError(t, err)
		assert.Len(t, tok, unsubscribe.TokenLen)
		assert.NotContains(t, tok, "=")
		got, err := tokenCodec.Decode(tok)
		require.NoError(t, err)
		assert.Equal(t, tc, got)
	}
}

func TestTokenIsDeterministicAndOpaque(t *testing.T) {
	t.Parallel()
	c := codec(t, secretA)
	org, msg := ids(t, 9)
	tok := unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: 1, Stream: model.StreamMarketing}
	first, err := c.Encode(tok)
	require.NoError(t, err)
	second, err := c.Encode(tok)
	require.NoError(t, err)
	assert.Equal(t, first, second, "the same recipient always gets the same token")

	tok.Recipient = 2
	other, err := c.Encode(tok)
	require.NoError(t, err)
	assert.NotEqual(t, first, other)

	// The IDs are encrypted: neither the organization nor the message
	// appears in the token in any common encoding.
	orgU, _ := org.UUID()
	msgU, _ := msg.UUID()
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.RawStdEncoding} {
		assert.NotContains(t, first, enc.EncodeToString(orgU[:8]))
		assert.NotContains(t, first, enc.EncodeToString(msgU[:8]))
	}
	assert.NotContains(t, first, strings.TrimPrefix(string(org), "org_"))
}

func TestRotation(t *testing.T) {
	t.Parallel()
	org, msg := ids(t, 1)
	tok := unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: 4, Stream: model.StreamMarketing}
	old, err := codec(t, secretA).Encode(tok)
	require.NoError(t, err)

	rotated := codec(t, secretB, secretA) // new secret first, old still verifies
	got, err := rotated.Decode(old)
	require.NoError(t, err)
	assert.Equal(t, tok, got)
	fresh, err := rotated.Encode(tok)
	require.NoError(t, err)
	assert.NotEqual(t, old, fresh, "new tokens are sealed with the new secret")

	dropped := codec(t, secretB)
	_, err = dropped.Decode(old)
	require.ErrorIs(t, err, unsubscribe.ErrInvalid, "a dropped secret no longer opens its tokens")
	got, err = dropped.Decode(fresh)
	require.NoError(t, err)
	assert.Equal(t, tok, got)
}

func TestTamperedTokensAreRejected(t *testing.T) {
	t.Parallel()
	tokenCodec := codec(t, secretA)
	org, msg := ids(t, 7)
	tok, err := tokenCodec.Encode(unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: 3, Stream: model.StreamMarketing})
	require.NoError(t, err)
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	require.NoError(t, err)
	for i := range raw {
		for _, bit := range []byte{0x01, 0x80} {
			mut := append([]byte(nil), raw...)
			mut[i] ^= bit
			_, err := tokenCodec.Decode(base64.RawURLEncoding.EncodeToString(mut))
			require.ErrorIs(t, err, unsubscribe.ErrInvalid, "byte %d bit %#x", i, bit)
			require.ErrorIs(t, err, model.ErrInvalid)
		}
	}
	for name, s := range map[string]string{
		"empty":     "",
		"truncated": tok[:len(tok)-1],
		"extended":  tok + "A",
		"padding":   tok[:len(tok)-1] + "=",
		"alphabet":  tok[:len(tok)-1] + "+",
		"random":    base64.RawURLEncoding.EncodeToString(randomBytes(t, 63)),
	} {
		_, err := tokenCodec.Decode(s)
		require.ErrorIs(t, err, unsubscribe.ErrInvalid, name)
	}
	// Non-canonical trailing bits decode to the same bytes in lax decoders;
	// the strict decoder refuses them, so every token has one spelling.
	last := tok[len(tok)-1]
	alt := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", last) ^ 1
	_, err = tokenCodec.Decode(tok[:len(tok)-1] + string("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"[alt]))
	require.ErrorIs(t, err, unsubscribe.ErrInvalid)
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}

func TestEncodeValidation(t *testing.T) {
	t.Parallel()
	c := codec(t, secretA)
	org, msg := ids(t, 2)
	for name, tok := range map[string]unsubscribe.Token{
		"bad org":       {OrgID: "org_x", MessageID: msg, Stream: model.StreamMarketing},
		"bad message":   {OrgID: org, MessageID: "msg_x", Stream: model.StreamMarketing},
		"negative rcpt": {OrgID: org, MessageID: msg, Recipient: -1, Stream: model.StreamMarketing},
		"rcpt too big":  {OrgID: org, MessageID: msg, Recipient: unsubscribe.MaxRecipients, Stream: model.StreamMarketing},
		"all streams":   {OrgID: org, MessageID: msg, Stream: model.StreamAll},
		"unknown":       {OrgID: org, MessageID: msg, Stream: "bulk"},
	} {
		_, err := c.Encode(tok)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	_, err := unsubscribe.New()
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = unsubscribe.New([]byte("short"))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = unsubscribe.ParseSecrets(" , ")
	require.ErrorIs(t, err, model.ErrInvalid)
	c, err := unsubscribe.ParseSecrets(" " + string(secretB) + " , " + string(secretA) + ",")
	require.NoError(t, err)
	org, msg := ids(t, 4)
	tok, err := codec(t, secretA).Encode(unsubscribe.Token{OrgID: org, MessageID: msg, Stream: model.StreamMarketing})
	require.NoError(t, err)
	_, err = c.Decode(tok)
	require.NoError(t, err, "every secret of the parsed keyring opens tokens")
}

func FuzzDecode(f *testing.F) {
	tokenCodec := codec(f, secretA, secretB)
	org, msg := ids(f, 5)
	good, err := tokenCodec.Encode(unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: 7, Stream: model.StreamMarketing})
	require.NoError(f, err)
	f.Add(good, []byte{}, byte(0), true)
	f.Add(good[:10], []byte{1, 2}, byte(9), false)
	f.Add(strings.Repeat("A", unsubscribe.TokenLen), []byte(nil), byte(255), true)
	f.Add("", []byte{0xff}, byte(1), false)
	f.Fuzz(func(t *testing.T, in string, seed []byte, idx byte, mkt bool) {
		// Invariant 1: whatever decodes re-encodes to the same token (one
		// spelling per token, nothing accepted that the codec did not seal).
		if tok, err := tokenCodec.Decode(in); err == nil {
			again, err := tokenCodec.Encode(tok)
			require.NoError(t, err)
			require.Equal(t, in, again)
		} else {
			require.ErrorIs(t, err, unsubscribe.ErrInvalid)
		}
		// Invariant 2: every encodable token round-trips.
		var o, m model.UUID
		copy(o[:], seed)
		copy(m[:], in)
		stream := model.StreamTransactional
		if mkt {
			stream = model.StreamMarketing
		}
		want := unsubscribe.Token{OrgID: model.NewOrgID(o), MessageID: model.NewMessageID(m), Recipient: int(idx), Stream: stream}
		s, err := tokenCodec.Encode(want)
		require.NoError(t, err)
		got, err := tokenCodec.Decode(s)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
}

func TestSignAndVerifyAcrossRotation(t *testing.T) {
	t.Parallel()
	data := []byte("contact-token-body")
	oldCodec := codec(t, secretA)
	mac := oldCodec.Sign("purpose-one", data)

	assert.True(t, oldCodec.Verify("purpose-one", data, mac))
	assert.True(t, codec(t, secretB, secretA).Verify("purpose-one", data, mac), "a rotated keyring still verifies the old secret")
	assert.False(t, codec(t, secretB).Verify("purpose-one", data, mac), "a removed secret no longer verifies")
	assert.False(t, oldCodec.Verify("purpose-two", data, mac), "a purpose cannot be replayed as another")
	assert.False(t, oldCodec.Verify("purpose-one", []byte("other"), mac), "the data is covered")
	assert.False(t, oldCodec.Verify("purpose-one", data, mac[:len(mac)-1]), "a truncated MAC fails")
}
