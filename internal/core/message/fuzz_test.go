package message

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func FuzzReadRaw(f *testing.F) {
	for _, s := range []string{"From: a@b.c\r\n\r\nx\r\n", "a\nb", "a\rb", "\r", "\r\n", ""} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		out, err := readRaw(bytes.NewReader(in), 1<<16)
		if err != nil {
			return
		}
		assert.Equal(t, in, out, "accepted content is unchanged")
		bareLF := bytes.Count(in, []byte("\n")) != bytes.Count(in, []byte("\r\n"))
		bareCR := bytes.Count(in, []byte("\r")) != bytes.Count(in, []byte("\r\n"))
		assert.False(t, bareLF || bareCR, "bare CR or LF accepted")
	})
}

func FuzzParseRawHeader(f *testing.F) {
	for _, s := range []string{
		"From: a@acme.com\r\n\r\nx", "From: a@acme.com\r\nFrom: b@x.org\r\n\r\n",
		"From: =?utf-8?q?x?= <a@acme.com>\r\n\r\n", "garbage",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		h, err := parseRawHeader(in)
		if err != nil {
			return
		}
		_, nerr := model.NormalizeEmail(h.from)
		require.NoError(t, nerr, "the From address is normalized")
	})
}

func FuzzCompose(f *testing.F) {
	f.Add("Name <a@acme.com>", "b@example.org", "Subject", "X-Ref", "value", "text", "<p>html</p>")
	f.Add("a@acme.com", "b@example.org", "S\r\nBcc: c@d.e", "X-A", "v\r\nBcc: x", "", "<b>")
	f.Fuzz(func(t *testing.T, from, to, subject, hname, hvalue, text, html string) {
		c, err := compose(&SendRequest{
			From: from, To: []string{to}, Subject: subject, Text: text, HTML: html,
			Headers: []Header{{Name: hname, Value: hvalue}}, IdempotencyKey: "k",
		})
		if err != nil {
			return
		}
		msg := buildMIME(c, "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2V", time.Unix(0, 0).UTC())
		headerEnd := bytes.Index(msg, []byte("\r\n\r\n"))
		require.Positive(t, headerEnd)
		header := string(msg[:headerEnd])
		for _, line := range strings.Split(header, "\r\n") {
			assert.NotContains(t, line, "\n", "no bare LF in headers")
			assert.NotContains(t, line, "\r", "no bare CR in headers")
			assert.False(t, strings.HasPrefix(strings.ToLower(line), "bcc:"), "no Bcc header injected")
		}
		assert.Equal(t, 1, strings.Count(strings.ToLower(header), "\r\nsubject:"), "exactly one Subject")
	})
}
