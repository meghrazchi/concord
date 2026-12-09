package authn

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateAndParseRoundTrip(t *testing.T) {
	t.Parallel()
	for _, kind := range []Kind{KindLive, KindTest, KindSMTP, KindMCP} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			k, err := Generate(kind)
			require.NoError(t, err)
			raw := k.Reveal()
			assert.True(t, strings.HasPrefix(raw, "concord_"+string(kind)+"_"))
			assert.Len(t, k.KeyID(), KeyIDLen)
			assert.Len(t, k.Secret(), SecretBytes)
			assert.Len(t, raw, len("concord_")+len(kind)+1+KeyIDLen+1+SecretLen)
			assert.Equal(t, strings.ToLower(raw), raw)

			parsed, err := Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, k, parsed)
			assert.Equal(t, kind, parsed.Kind())
			assert.Equal(t, "concord_"+string(kind)+"_"+k.KeyID(), parsed.Prefix())

			pk, pid, err := ParsePrefix(parsed.Prefix())
			require.NoError(t, err)
			assert.Equal(t, kind, pk)
			assert.Equal(t, k.KeyID(), pid)
		})
	}
}

func TestGenerateIsRandom(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for range 100 {
		k, err := Generate(KindLive)
		require.NoError(t, err)
		require.False(t, seen[k.Reveal()])
		seen[k.Reveal()] = true
	}
}

func TestGenerateErrors(t *testing.T) {
	t.Parallel()
	_, err := Generate("prod")
	require.ErrorIs(t, err, ErrInvalidKind)
	_, err = generateFrom(iotest.ErrReader(errors.New("no entropy")), KindLive)
	require.ErrorContains(t, err, "no entropy")
}

func TestGenerateDeterministicWithReader(t *testing.T) {
	t.Parallel()
	k, err := generateFrom(bytes.NewReader(make([]byte, 64)), KindTest)
	require.NoError(t, err)
	assert.Equal(t, "concord_test_aaaaaaaaaaaa_"+strings.Repeat("a", SecretLen), k.Reveal())
}

func TestSecretIsNeverPrinted(t *testing.T) {
	t.Parallel()
	k, err := Generate(KindLive)
	require.NoError(t, err)
	secretPart := strings.TrimPrefix(k.Reveal(), k.Prefix()+"_")
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "key", k)
	for _, s := range []string{
		k.String(), fmt.Sprintf("%v %+v %#v %s %q", k, k, k, k, k), buf.String(),
	} {
		assert.NotContains(t, s, secretPart)
		assert.Contains(t, s, k.Prefix())
	}

	sec := k.Secret()
	sec[0] ^= 0xff
	assert.NotEqual(t, sec[0], k.Secret()[0], "Secret returns a copy")
}

func TestParseRejectsMalformed(t *testing.T) {
	t.Parallel()
	k, err := generateFrom(bytes.NewReader(bytes.Repeat([]byte{7}, 64)), KindLive)
	require.NoError(t, err)
	good := k.Reveal()
	secret := strings.TrimPrefix(good, k.Prefix()+"_")
	cases := map[string]string{
		"empty":              "",
		"no prefix":          strings.TrimPrefix(good, "concord_"),
		"wrong prefix":       "concorx" + good[7:],
		"unknown kind":       strings.Replace(good, "_live_", "_prod_", 1),
		"no kind separator":  "concord_live",
		"upper case":         strings.ToUpper(good),
		"leading space":      " " + good,
		"trailing newline":   good + "\n",
		"padding":            good + "====",
		"short secret":       good[:len(good)-1],
		"long secret":        good + "a",
		"short key id":       k.Prefix()[:len(k.Prefix())-1] + "_" + secret + "a",
		"bad id char":        "concord_live_" + "aaaaaaaaaaa1_" + secret,
		"bad secret char":    k.Prefix() + "_" + secret[:10] + "0" + secret[11:],
		"missing underscore": k.Prefix() + "x" + secret,
		"non canonical tail": k.Prefix() + "_" + secret[:SecretLen-1] + "b",
		"too long":           good + strings.Repeat("a", 1000),
		"unicode":            strings.Replace(good, "a", "á", 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(raw)
			require.ErrorIs(t, err, ErrMalformedKey)
			if raw != "" {
				assert.NotContains(t, err.Error(), raw)
			}
		})
	}
}

func TestParsePrefixRejectsMalformed(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"", "concord_live", "concord_live_", "concord_prod_aaaaaaaaaaaa", "concord_live_aaaaaaaaaaa",
		"concord_live_aaaaaaaaaaaaa", "concord_live_AAAAAAAAAAAA", "x_live_aaaaaaaaaaaa",
		"concord_live_aaaaaaaaaaa!", strings.Repeat("a", 500),
	} {
		_, _, err := ParsePrefix(p)
		require.ErrorIs(t, err, ErrMalformedKey, p)
	}
}

func TestKindValid(t *testing.T) {
	t.Parallel()
	assert.True(t, KindMCP.Valid())
	assert.False(t, Kind("").Valid())
	assert.False(t, Kind("LIVE").Valid())
}

func FuzzParse(f *testing.F) {
	k, err := Generate(KindSMTP)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(k.Reveal())
	f.Add(k.Prefix())
	f.Add("concord_live_aaaaaaaaaaaa_" + strings.Repeat("a", SecretLen))
	f.Add("Bearer concord_live_x")
	f.Add("")
	f.Fuzz(func(t *testing.T, raw string) {
		key, err := Parse(raw)
		if err != nil {
			if !errors.Is(err, ErrMalformedKey) {
				t.Fatalf("unexpected error type: %v", err)
			}
			return
		}
		// Invariant: anything accepted is canonical and round-trips exactly.
		if key.Reveal() != raw {
			t.Fatalf("round trip mismatch: %q", raw)
		}
		if !key.Kind().Valid() || len(key.KeyID()) != KeyIDLen || len(key.Secret()) != SecretBytes {
			t.Fatalf("accepted key with invalid parts: %q", raw)
		}
		if strings.Contains(key.String(), raw[len(key.Prefix())+1:]) {
			t.Fatal("secret leaked by String")
		}
	})
}
