package unsubscribe_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/unsubscribe"
)

func TestNewHeadersValidation(t *testing.T) {
	t.Parallel()
	tokenCodec := codec(t, secretA)
	for _, ok := range []string{"https://unsub.example.com", "https://unsub.example.com/", "https://unsub.example.com:8443"} {
		_, err := unsubscribe.NewHeaders(tokenCodec, ok, false)
		require.NoError(t, err, ok)
	}
	for _, bad := range []string{
		"", "unsub.example.com", "http://unsub.example.com", "https://unsub.example.com/x", "https://u@unsub.example.com",
		"https://unsub.example.com/?q=1", "https://unsub.example.com/#f", "ftp://unsub.example.com", "https://" + strings.Repeat("a", 200) + ".com",
		"https://%zz",
	} {
		_, err := unsubscribe.NewHeaders(tokenCodec, bad, false)
		require.ErrorIs(t, err, model.ErrInvalid, bad)
	}
	_, err := unsubscribe.NewHeaders(tokenCodec, "http://localhost:8081", true)
	require.NoError(t, err, "http is allowed in development")
	_, err = unsubscribe.NewHeaders(nil, "https://unsub.example.com", false)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestPrepend(t *testing.T) {
	t.Parallel()
	c := codec(t, secretA)
	headers, err := unsubscribe.NewHeaders(c, "https://unsub.example.com/", false)
	require.NoError(t, err)
	org, msg := ids(t, 8)
	tok := unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: 2, Stream: model.StreamMarketing}
	body := []byte("From: a@acme.test\r\nSubject: x\r\n\r\nhi\r\n")
	out, err := headers.Prepend(body, tok)
	require.NoError(t, err)
	enc, err := c.Encode(tok)
	require.NoError(t, err)
	want := "List-Unsubscribe: <https://unsub.example.com/u/" + enc + ">\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" + string(body)
	assert.Equal(t, want, string(out))
	for line := range strings.SplitSeq(string(out), "\r\n") {
		assert.LessOrEqual(t, len(line), 998, "RFC 5322 line limit")
	}
	assert.True(t, unsubscribe.HasListUnsubscribe(out))

	_, err = headers.Prepend(body, unsubscribe.Token{OrgID: org, MessageID: msg, Recipient: -1, Stream: model.StreamMarketing})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestHasListUnsubscribe(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"From: a@b.c\r\nList-Unsubscribe: <https://x/u>\r\n\r\nbody":                   true,
		"From: a@b.c\r\nlist-unsubscribe: <mailto:u@x>\r\n\r\nbody":                    true,
		"From: a@b.c\r\nList-Unsubscribe:\r\n\r\nbody":                                 false,
		"From: a@b.c\r\nSubject: x\r\n\r\nList-Unsubscribe: <https://x/u>\r\n":         false,
		"From: a@b.c\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\nbody": false,
		"From: a@b.c\r\nList-Unsubscribe: <https://x/u>":                               true,
		"":                     false,
		"not a header\r\n\r\n": false,
		"From: a@b.c\r\nX-Folded: a\r\n b\r\nList-Unsubscribe:\r\n <https://x/u>\r\n\r\nbody": true,
	} {
		assert.Equal(t, want, unsubscribe.HasListUnsubscribe([]byte(in)), "%q", in)
	}
}
