package tracking_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/tracking"
)

// FuzzRewrite feeds arbitrary bytes as a whole message. The rewriter must
// never panic, must return the input untouched unless it rewrote, and every
// click token it writes must open to a destination that is a trackable URL
// (so no input can make it mint a token for an unsafe destination).
func FuzzRewrite(f *testing.F) {
	f.Add(string(htmlMessage("", `<a href="https://a.test/x?y=1&amp;z=2">x</a><a href=mailto:a@b.test>m</a></body>`)))
	f.Add(alternative)
	f.Add("Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\nPGEgaHJlZj0iaHR0cHM6Ly9hLnRlc3QiPng8L2E+\r\n--b--")
	f.Add("Content-Type: text/html\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<a href=3D\"https://a.test\">x</a>")
	f.Add("<<<>>><a href=\"")
	f.Add("")
	rewriter, codec := newRewriterForFuzz()
	f.Fuzz(func(t *testing.T, raw string) {
		res, err := rewriter.Rewrite(t.Context(), []byte(raw), target(1))
		require.NoError(t, err)
		if res.Outcome != tracking.OutcomeRewritten {
			assert.Equal(t, raw, string(res.Message))
			assert.Zero(t, res.Links)
			return
		}
		for _, text := range []string{string(res.Message), decodedQP(string(res.Message))} {
			for _, m := range clickURLPattern.FindAllStringSubmatch(text, -1) {
				token, err := codec.Decode(m[1])
				if err != nil {
					continue // a token cut by a soft line break in the encoded form
				}
				assert.True(t, tracking.TrackableURL(token.URL), "%q", token.URL)
				assert.True(t, strings.HasPrefix(token.URL, "http"))
			}
		}
	})
}

var qpBreak = regexp.MustCompile(`=\r?\n`)

func decodedQP(s string) string { return qpBreak.ReplaceAllString(s, "") }

func newRewriterForFuzz() (*tracking.Rewriter, *tracking.Codec) {
	codec, err := tracking.New([]byte(secretA))
	if err != nil {
		panic(err)
	}
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{Codec: codec, Now: func() time.Time { return epoch }})
	if err != nil {
		panic(err)
	}
	return rewriter, codec
}

// FuzzDecode feeds arbitrary strings to the token decoder: it must never
// panic, and whatever it accepts must be re-encodable to a token that opens
// to the same value (a forged token never decodes).
func FuzzDecode(f *testing.F) {
	codec, err := tracking.New([]byte(secretA))
	require.NoError(f, err)
	for _, token := range []tracking.Token{clickToken(), openToken()} {
		enc, err := codec.Encode(token)
		require.NoError(f, err)
		f.Add(enc)
	}
	f.Add("")
	f.Add(strings.Repeat("A", 100))
	f.Fuzz(func(t *testing.T, s string) {
		token, err := codec.Decode(s)
		if err != nil {
			return
		}
		again, err := codec.Encode(token)
		require.NoError(t, err)
		back, err := codec.Decode(again)
		require.NoError(t, err)
		assert.Equal(t, token, back)
	})
}
