package verp_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/verp"
)

var (
	secretA = bytes.Repeat([]byte("a"), 32)
	secretB = bytes.Repeat([]byte("b"), 40)
)

func ids(tb testing.TB, n byte) (model.OrgID, model.MessageID) {
	tb.Helper()
	var o, m model.UUID
	for i := range o {
		o[i] = n + byte(i)
		m[i] = 0xff - n - byte(i)
	}
	return model.NewOrgID(o), model.NewMessageID(m)
}

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	codec, err := verp.New(secretA)
	require.NoError(t, err)
	org, msg := ids(t, 1)
	for _, idx := range []int{0, 1, 49, 255} {
		tok := verp.Token{OrgID: org, MessageID: msg, Recipient: idx}
		addr, err := codec.Address(tok, "bounce.example.com")
		require.NoError(t, err)
		local, _, _ := strings.Cut(addr, "@")
		assert.Len(t, local, verp.LocalPartLen)
		assert.LessOrEqual(t, len(local), 64, "RFC 5321 local-part limit")
		assert.Equal(t, strings.ToLower(local), local)
		got, err := codec.Decode(addr)
		require.NoError(t, err)
		assert.Equal(t, tok, got)
		// Receivers may fold the case of the local part.
		got, err = codec.Decode(strings.ToUpper(local))
		require.NoError(t, err)
		assert.Equal(t, tok, got)
	}
}

func TestRotation(t *testing.T) {
	t.Parallel()
	old, err := verp.New(secretA)
	require.NoError(t, err)
	rotated, err := verp.New(secretB, secretA)
	require.NoError(t, err)
	onlyNew, err := verp.New(secretB)
	require.NoError(t, err)
	org, msg := ids(t, 2)
	addr, err := old.Address(verp.Token{OrgID: org, MessageID: msg, Recipient: 3}, "x")
	require.NoError(t, err)
	_, err = rotated.Decode(addr)
	require.NoError(t, err, "old tokens verify during rotation")
	_, err = onlyNew.Decode(addr)
	require.ErrorIs(t, err, verp.ErrInvalid, "a retired secret no longer verifies")
}

func TestDecodeRejects(t *testing.T) {
	t.Parallel()
	codec, err := verp.New(secretA)
	require.NoError(t, err)
	other, err := verp.New(secretB)
	require.NoError(t, err)
	org, msg := ids(t, 3)
	good, err := codec.LocalPart(verp.Token{OrgID: org, MessageID: msg, Recipient: 1})
	require.NoError(t, err)
	forged, err := other.LocalPart(verp.Token{OrgID: org, MessageID: msg, Recipient: 1})
	require.NoError(t, err)
	flip := []byte(good)
	flip[10] = map[bool]byte{true: 'b', false: 'a'}[flip[10] == 'a']
	cases := map[string]string{
		"empty":         "",
		"short":         good[:20],
		"long":          good + "a",
		"prefix":        "x" + good[1:],
		"alphabet":      good[:10] + "1" + good[11:],
		"tampered":      string(flip),
		"other secret":  forged,
		"plain address": "noreply@example.com",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := codec.Decode(in)
			require.ErrorIs(t, err, verp.ErrInvalid)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func TestEncodeRejects(t *testing.T) {
	t.Parallel()
	codec, err := verp.New(secretA)
	require.NoError(t, err)
	org, msg := ids(t, 4)
	for name, tok := range map[string]verp.Token{
		"bad org":      {OrgID: "org_x", MessageID: msg},
		"bad message":  {OrgID: org, MessageID: "msg_x"},
		"negative":     {OrgID: org, MessageID: msg, Recipient: -1},
		"out of range": {OrgID: org, MessageID: msg, Recipient: verp.MaxRecipients},
	} {
		_, err := codec.LocalPart(tok)
		require.ErrorIs(t, err, model.ErrInvalid, name)
		_, err = codec.Address(tok, "d")
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestNewRejects(t *testing.T) {
	t.Parallel()
	_, err := verp.New()
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = verp.New([]byte("short"))
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = verp.ParseSecrets(" , ")
	require.ErrorIs(t, err, model.ErrInvalid)
	c, err := verp.ParseSecrets(" " + string(secretB) + " , " + string(secretA))
	require.NoError(t, err)
	require.NotNil(t, c)
}

// FuzzDecode checks that Decode never panics, that anything it accepts
// re-encodes to the same (lower-case) local part, and that encoding any
// token round-trips.
func FuzzDecode(f *testing.F) {
	codec, err := verp.New(secretA)
	require.NoError(f, err)
	org, msg := ids(f, 5)
	good, err := codec.LocalPart(verp.Token{OrgID: org, MessageID: msg, Recipient: 7})
	require.NoError(f, err)
	f.Add(good, []byte{}, byte(0))
	f.Add(good+"@bounce.example.com", []byte{1, 2}, byte(9))
	f.Add("b", []byte{}, byte(255))
	f.Add(strings.Repeat("a", verp.LocalPartLen), []byte(nil), byte(1))
	f.Fuzz(func(t *testing.T, in string, seed []byte, idx byte) {
		tok, err := codec.Decode(in)
		if err == nil {
			local := in
			if at := strings.LastIndexByte(in, '@'); at >= 0 {
				local = in[:at]
			}
			again, err := codec.LocalPart(tok)
			require.NoError(t, err)
			require.Equal(t, strings.ToLower(local), again)
		}
		var o, m model.UUID
		copy(o[:], seed)
		copy(m[:], in)
		want := verp.Token{OrgID: model.NewOrgID(o), MessageID: model.NewMessageID(m), Recipient: int(idx)}
		lp, err := codec.LocalPart(want)
		require.NoError(t, err)
		got, err := codec.Decode(lp)
		require.NoError(t, err)
		require.Equal(t, want, got)
	})
}
