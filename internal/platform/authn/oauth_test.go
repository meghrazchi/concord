package authn

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOAuthTokenRoundTrip(t *testing.T) {
	t.Parallel()
	for _, kind := range []OAuthKind{OAuthAccess, OAuthRefresh, OAuthCode} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			tok, hash, err := NewOAuthToken(kind, nil)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(tok, string(kind)))
			assert.Len(t, tok, len(kind)+oauthEncodedLen)
			assert.Len(t, hash, OAuthHashLen)
			got, err := ParseOAuthToken(kind, tok)
			require.NoError(t, err)
			assert.Equal(t, hash, got)
			for _, other := range []OAuthKind{OAuthAccess, OAuthRefresh, OAuthCode} {
				if other == kind {
					continue
				}
				_, err := ParseOAuthToken(other, tok)
				require.ErrorIs(t, err, ErrMalformedOAuthToken, "a %s token parses as %s", kind, other)
			}
			_, err = Parse(tok)
			require.ErrorIs(t, err, ErrMalformedKey, "an oauth token parses as a credential key")
		})
	}
}

func TestNewOAuthTokenDeterministic(t *testing.T) {
	t.Parallel()
	seed := bytes.Repeat([]byte{7}, 32)
	tok, hash, err := NewOAuthToken(OAuthAccess, bytes.NewReader(seed))
	require.NoError(t, err)
	sum := sha256.Sum256(seed)
	assert.Equal(t, sum[:], hash)
	assert.Equal(t, "concord_oat_BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc", tok)
}

func TestNewOAuthTokenErrors(t *testing.T) {
	t.Parallel()
	_, _, err := NewOAuthToken("concord_bad_", nil)
	require.Error(t, err)
	_, _, err = NewOAuthToken(OAuthAccess, bytes.NewReader(nil))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrMalformedOAuthToken)
}

func TestParseOAuthTokenRejects(t *testing.T) {
	t.Parallel()
	good, _, err := NewOAuthToken(OAuthAccess, bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
	require.NoError(t, err)
	cases := map[string]string{
		"empty":         "",
		"prefix only":   "concord_oat_",
		"short":         good[:len(good)-1],
		"long":          good + "A",
		"padding":       good[:len(good)-1] + "=",
		"std alphabet":  good[:len(good)-1] + "+",
		"non canonical": good[:len(good)-1] + "F", // last char carries 2 unused bits
		"upper prefix":  strings.ToUpper(good[:12]) + good[12:],
		"space":         " " + good,
		"unicode":       good[:len(good)-1] + "é",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseOAuthToken(OAuthAccess, in)
			require.ErrorIs(t, err, ErrMalformedOAuthToken)
		})
	}
	_, err = ParseOAuthToken("concord_x_", good)
	require.ErrorIs(t, err, ErrMalformedOAuthToken)
}

func TestValidBearer(t *testing.T) {
	t.Parallel()
	key, err := Generate(KindMCP)
	require.NoError(t, err)
	at, _, err := NewOAuthToken(OAuthAccess, nil)
	require.NoError(t, err)
	rt, _, err := NewOAuthToken(OAuthRefresh, nil)
	require.NoError(t, err)
	assert.True(t, ValidBearer(key.Reveal()))
	assert.True(t, ValidBearer(at))
	assert.True(t, IsOAuthAccessToken(at))
	assert.False(t, IsOAuthAccessToken(key.Reveal()))
	assert.False(t, ValidBearer(rt), "a refresh token is never a bearer")
	assert.False(t, ValidBearer(at+"x"))
	assert.False(t, ValidBearer("garbage"))
}

func FuzzParseOAuthToken(f *testing.F) {
	validToken, _, err := NewOAuthToken(OAuthAccess, bytes.NewReader(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{validToken, "", "concord_oat_", validToken + "=", "concord_ort_" + validToken[12:]} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, token string) {
		hash, err := ParseOAuthToken(OAuthAccess, token)
		if err != nil {
			if hash != nil {
				t.Fatal("hash returned with an error")
			}
			return
		}
		if len(hash) != OAuthHashLen || !strings.HasPrefix(token, string(OAuthAccess)) || len(token) != len(OAuthAccess)+oauthEncodedLen {
			t.Fatalf("accepted a malformed token %q", token)
		}
		// Canonical: re-encoding the decoded bytes gives the same string.
		raw, decodeErr := oauthEncoding.DecodeString(token[len(OAuthAccess):])
		if decodeErr != nil || string(OAuthAccess)+oauthEncoding.EncodeToString(raw) != token {
			t.Fatalf("accepted a non-canonical token %q", token)
		}
	})
}

func TestIsOAuthToken(t *testing.T) {
	t.Parallel()
	for _, k := range []OAuthKind{OAuthAccess, OAuthRefresh, OAuthCode} {
		tok, _, err := NewOAuthToken(k, nil)
		require.NoError(t, err)
		assert.True(t, IsOAuthToken(tok), k)
	}
	assert.False(t, IsOAuthToken("concord_live_abc"))
	assert.False(t, IsOAuthToken(""))
}
