package tracking_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/tracking"
)

const (
	secretA = "tracking-secret-A-0123456789abcdef-0123"
	secretB = "tracking-secret-B-0123456789abcdef-0123"
	org     = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2A")
	msg     = model.MessageID("msg_01JE5Z3W3Q8V7K2N4M6P8R0T2A")
)

var epoch = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

func newCodec(t *testing.T, secrets ...string) *tracking.Codec {
	t.Helper()
	raw := make([][]byte, len(secrets))
	for i, s := range secrets {
		raw[i] = []byte(s)
	}
	codec, err := tracking.New(raw...)
	require.NoError(t, err)
	return codec
}

func clickToken() tracking.Token {
	return tracking.Token{
		Kind: tracking.KindClick, OrgID: org, MessageID: msg, Recipient: 3, Link: 12,
		ExpiresAt: epoch.Add(24 * time.Hour), URL: "https://shop.acme.test/sale?id=7&utm=a",
	}
}

func openToken() tracking.Token {
	return tracking.Token{Kind: tracking.KindOpen, OrgID: org, MessageID: msg, Recipient: 49, ExpiresAt: epoch.Add(time.Hour)}
}

func TestTokenRoundTrip(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	for name, want := range map[string]tracking.Token{"click": clickToken(), "open": openToken()} {
		enc, err := codec.Encode(want)
		require.NoError(t, err, name)
		got, err := codec.Decode(enc)
		require.NoError(t, err, name)
		assert.Equal(t, want, got, name)
		again, err := codec.Encode(want)
		require.NoError(t, err)
		assert.Equal(t, enc, again, "%s: a token is deterministic for its payload", name)
		assert.LessOrEqual(t, len(enc), tracking.MaxTokenBytes)
		assert.NotContains(t, enc, "acme", "the destination is sealed, not visible")
	}
}

func TestLongestTokenFitsTheLimit(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	token := clickToken()
	token.URL = "https://a.test/" + strings.Repeat("x", tracking.MaxURLBytes-len("https://a.test/"))
	require.Len(t, token.URL, tracking.MaxURLBytes)
	enc, err := codec.Encode(token)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(enc), tracking.MaxTokenBytes)
	got, err := codec.Decode(enc)
	require.NoError(t, err)
	assert.Equal(t, token.URL, got.URL)
}

// TestTamperedTokenNeverOpens flips every character of a token: none of the
// results may open, so the destination cannot be edited.
func TestTamperedTokenNeverOpens(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	enc, err := codec.Encode(clickToken())
	require.NoError(t, err)
	for i := range len(enc) {
		for _, replacement := range []byte{'A', 'B', '-', '_', '0'} {
			if enc[i] == replacement {
				continue
			}
			forged := enc[:i] + string(replacement) + enc[i+1:]
			_, err := codec.Decode(forged)
			require.ErrorIs(t, err, tracking.ErrInvalid, "position %d", i)
		}
	}
}

func TestInvalidTokensAreRejected(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	enc, err := codec.Encode(clickToken())
	require.NoError(t, err)
	other, err := newCodec(t, secretB).Encode(clickToken())
	require.NoError(t, err)
	for name, token := range map[string]string{
		"empty": "", "garbage": "!!!!", "not base64": strings.Repeat("%", 80), "truncated": enc[:len(enc)-1], "short": enc[:20],
		"extended": enc + "A", "another keyring": other, "too long": strings.Repeat("A", tracking.MaxTokenBytes+1),
		"padding": enc + "=",
	} {
		_, err := codec.Decode(token)
		require.ErrorIs(t, err, tracking.ErrInvalid, name)
		assert.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestKeyRingRotation(t *testing.T) {
	t.Parallel()
	old := newCodec(t, secretA)
	enc, err := old.Encode(clickToken())
	require.NoError(t, err)

	rotated := newCodec(t, secretB, secretA)
	got, err := rotated.Decode(enc)
	require.NoError(t, err, "a token sealed before the rotation keeps working")
	assert.Equal(t, clickToken(), got)
	fresh, err := rotated.Encode(clickToken())
	require.NoError(t, err)
	assert.NotEqual(t, enc, fresh, "new tokens are sealed with the first secret")
	_, err = old.Decode(fresh)
	require.ErrorIs(t, err, tracking.ErrInvalid)

	_, err = newCodec(t, secretB).Decode(enc)
	assert.ErrorIs(t, err, tracking.ErrInvalid, "a dropped secret no longer opens its tokens")
}

func TestTokenExpiry(t *testing.T) {
	t.Parallel()
	token := clickToken()
	assert.False(t, token.Expired(token.ExpiresAt.Add(-time.Second)))
	assert.True(t, token.Expired(token.ExpiresAt), "expired at the instant")
	assert.True(t, token.Expired(token.ExpiresAt.Add(time.Hour)))
}

func TestEncodeRejectsWhatItCannotCarry(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	with := func(mutate func(*tracking.Token)) tracking.Token {
		token := clickToken()
		mutate(&token)
		return token
	}
	for name, token := range map[string]tracking.Token{
		"bad org":            with(func(t *tracking.Token) { t.OrgID = "x" }),
		"bad message":        with(func(t *tracking.Token) { t.MessageID = "x" }),
		"negative recipient": with(func(t *tracking.Token) { t.Recipient = -1 }),
		"recipient too big":  with(func(t *tracking.Token) { t.Recipient = tracking.MaxRecipients }),
		"negative link":      with(func(t *tracking.Token) { t.Link = -1 }),
		"link too big":       with(func(t *tracking.Token) { t.Link = tracking.MaxLinks }),
		"no expiry":          with(func(t *tracking.Token) { t.ExpiresAt = time.Time{} }),
		"expiry after 2106":  with(func(t *tracking.Token) { t.ExpiresAt = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC) }),
		"unknown kind":       with(func(t *tracking.Token) { t.Kind = 9 }),
		"no kind":            with(func(t *tracking.Token) { t.Kind = 0 }),
		"click without url":  with(func(t *tracking.Token) { t.URL = "" }),
		"javascript url":     with(func(t *tracking.Token) { t.URL = "javascript:alert(1)" }),
		"open with url":      with(func(t *tracking.Token) { t.Kind = tracking.KindOpen }),
		"long url":           with(func(t *tracking.Token) { t.URL = "https://a.test/" + strings.Repeat("x", tracking.MaxURLBytes) }),
	} {
		_, err := codec.Encode(token)
		assert.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestTrackableURL(t *testing.T) {
	t.Parallel()
	for url, want := range map[string]bool{
		"https://shop.acme.test/a?b=c#d": true, "http://shop.acme.test": true, "https://shop.acme.test:8443/x": true,
		"https://shop.acme.test?x=1": true, "https://[2001:db8::1]/x": true,
		"": false, "ftp://x.test/": false, "mailto:a@b.test": false, "javascript:alert(1)": false, "//evil.test/x": false,
		"/relative": false, "HTTPS://shop.acme.test": false, "https://": false, "https:///path": false, "https://:80/x": false,
		"https://user:pw@shop.acme.test/": false, "https://u@shop.acme.test/": false, "https://shop.acme.test/a b": false,
		"https://shop.acme.test/\r\nx": false, "https://shop.acme.test/\x00": false, "https://shop.acme.test/é": false,
		"https://shop.acme.test/\x7f": false,
	} {
		assert.Equal(t, want, tracking.TrackableURL(url), "%q", url)
	}
}

func TestNewAndParseSecrets(t *testing.T) {
	t.Parallel()
	_, err := tracking.New()
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = tracking.New([]byte("short"))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = tracking.ParseSecrets(" , ")
	require.ErrorIs(t, err, model.ErrInvalid)
	codec, err := tracking.ParseSecrets(secretA + " , " + secretB)
	require.NoError(t, err)
	enc, err := newCodec(t, secretB).Encode(openToken())
	require.NoError(t, err)
	_, err = codec.Decode(enc)
	assert.NoError(t, err, "every secret of the list opens")
}

// TestTokenDoesNotRevealItsContent: two messages' tokens share no prefix and
// carry nothing readable.
func TestTokenDoesNotRevealItsContent(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	a, err := codec.Encode(openToken())
	require.NoError(t, err)
	other := openToken()
	other.MessageID = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	b, err := codec.Encode(other)
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
	assert.NotEqual(t, a[:10], b[:10], "the synthetic IV differs, so no shared prefix beyond the version")
}
