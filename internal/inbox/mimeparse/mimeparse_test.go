package mimeparse_test

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
)

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

func TestParseMultipart(t *testing.T) {
	t.Parallel()
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 fake"))
	raw := crlf(`From: =?UTF-8?B?QW7DoQ==?= <ana@example.org>
To: reply+42@tickets.example.com, Bob <bob@example.com>
Subject: =?ISO-8859-1?Q?caf=E9?=
Message-ID: <abc@example.org>
X-Other: dropped
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="outer"

--outer
Content-Type: multipart/alternative; boundary="inner"

--inner
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

Ol=E1 mundo
--inner
Content-Type: text/html; charset=utf-8

<p>Hello <b>world</b></p>
--inner--
--outer
Content-Type: application/pdf; name="..\..\etc\inv.pdf"
Content-Disposition: attachment; filename="../../etc/inv.pdf"
Content-Transfer-Encoding: base64

` + pdf[:10] + `
` + pdf[10:] + `
--outer
Content-Type: image/png
Content-ID: <logo@x>
Content-Disposition: inline; filename="logo.png"

PNG
--outer--
`)
	parsed := mimeparse.Parse(raw, mimeparse.Limits{})
	assert.False(t, parsed.Partial)
	assert.False(t, parsed.Malformed)
	assert.Equal(t, "Aná <ana@example.org>", parsed.Header("from"))
	assert.Equal(t, "café", parsed.Header("Subject"))
	assert.Equal(t, "<abc@example.org>", parsed.Header("Message-ID"))
	assert.Empty(t, parsed.Header("X-Other"))
	assert.Equal(t, "Olá mundo", strings.TrimSpace(parsed.Text))
	assert.Equal(t, "<p>Hello <b>world</b></p>", strings.TrimSpace(parsed.HTML))
	require.Len(t, parsed.Attachments, 2)
	a := parsed.Attachments[0]
	assert.Equal(t, "inv.pdf", a.Filename)
	assert.Equal(t, "application/pdf", a.ContentType)
	assert.Equal(t, "%PDF-1.4 fake", string(a.Data))
	assert.Equal(t, int64(13), a.Size)
	assert.Len(t, a.SHA256, 64)
	assert.True(t, parsed.Attachments[1].Inline)
	assert.Equal(t, "logo@x", parsed.Attachments[1].ContentID)
	assert.Equal(t, []string{"reply+42@tickets.example.com", "bob@example.com"}, mimeparse.AddressList(parsed.Header("To"), 10))
	assert.Equal(t, []string{"reply+42@tickets.example.com"}, mimeparse.AddressList(parsed.Header("To"), 1))
	assert.Empty(t, mimeparse.AddressList("not an address", 10))
}

func TestParsePlainAndLimits(t *testing.T) {
	t.Parallel()
	m := mimeparse.Parse(crlf("Subject: hi\n\nbody text\n"), mimeparse.Limits{})
	assert.Equal(t, "body text\r\n", m.Text)

	t.Run("text bound", func(t *testing.T) {
		t.Parallel()
		m := mimeparse.Parse(crlf("Subject: x\n\n"+strings.Repeat("é", 100)), mimeparse.Limits{MaxTextBytes: 11})
		assert.Equal(t, strings.Repeat("é", 5), m.Text)
	})
	t.Run("part bound", func(t *testing.T) {
		t.Parallel()
		raw := crlf("Content-Type: application/octet-stream\n\n" + strings.Repeat("x", 100))
		m := mimeparse.Parse(raw, mimeparse.Limits{MaxPartBytes: 10})
		assert.True(t, m.Partial)
		require.Len(t, m.Attachments, 1)
		assert.Len(t, m.Attachments[0].Data, 10)
	})
	t.Run("depth bound", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		b.WriteString("Content-Type: multipart/mixed; boundary=b0\n\n")
		for i := range 20 {
			b.WriteString("--b" + itoa(i) + "\nContent-Type: multipart/mixed; boundary=b" + itoa(i+1) + "\n\n")
		}
		m := mimeparse.Parse(crlf(b.String()), mimeparse.Limits{MaxDepth: 3})
		assert.True(t, m.Partial || m.Malformed)
	})
	t.Run("part count bound", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		b.WriteString("Content-Type: multipart/mixed; boundary=b\n\n")
		for range 10 {
			b.WriteString("--b\nContent-Type: application/x-a\n\nx\n")
		}
		b.WriteString("--b--\n")
		m := mimeparse.Parse(crlf(b.String()), mimeparse.Limits{MaxParts: 4})
		assert.True(t, m.Partial)
		assert.Len(t, m.Attachments, 3)
		m = mimeparse.Parse(crlf(b.String()), mimeparse.Limits{MaxAttachments: 2})
		assert.True(t, m.Partial)
		assert.Len(t, m.Attachments, 2)
	})
	t.Run("header bound", func(t *testing.T) {
		t.Parallel()
		m := mimeparse.Parse(crlf("X-Big: "+strings.Repeat("a", 500)+"\n\nbody"), mimeparse.Limits{MaxHeaderBytes: 100})
		assert.True(t, m.Partial)
	})
	t.Run("total bound", func(t *testing.T) {
		t.Parallel()
		raw := crlf("Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: application/x-a\n\n" +
			strings.Repeat("y", 30) + "\n--b\nContent-Type: application/x-a\n\n" + strings.Repeat("z", 30) + "\n--b--\n")
		m := mimeparse.Parse(raw, mimeparse.Limits{MaxTotalBytes: 40})
		assert.True(t, m.Partial)
	})
	t.Run("malformed", func(t *testing.T) {
		t.Parallel()
		assert.True(t, mimeparse.Parse([]byte("no header line\r\n"), mimeparse.Limits{}).Malformed)
		m := mimeparse.Parse(crlf("Content-Type: multipart/mixed\n\nx"), mimeparse.Limits{})
		assert.True(t, m.Malformed)
		m = mimeparse.Parse(crlf("Content-Type: text/plain\nContent-Transfer-Encoding: base64\n\n!!!!"), mimeparse.Limits{})
		assert.Empty(t, m.Text)
	})
	t.Run("unknown charset kept", func(t *testing.T) {
		t.Parallel()
		m := mimeparse.Parse(crlf("Content-Type: text/plain; charset=x-nope\n\nabc\xff"), mimeparse.Limits{})
		assert.Equal(t, "abc\uFFFD", m.Text)
	})
	t.Run("bad content type defaults to text", func(t *testing.T) {
		t.Parallel()
		m := mimeparse.Parse(crlf("Content-Type: ;;;\n\nhello"), mimeparse.Limits{})
		assert.Equal(t, "hello", m.Text)
	})
}

func itoa(i int) string {
	if i < 10 {
		return string(rune('0' + i))
	}
	return itoa(i/10) + string(rune('0'+i%10))
}

func TestSanitizeFilename(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"report.pdf":             "report.pdf",
		"../../etc/passwd":       "passwd",
		`C:\Users\x\evil.exe`:    "evil.exe",
		".htaccess":              "htaccess",
		"a\x00b\nc.txt":          "abc.txt",
		"":                       "",
		"/":                      "",
		"wh?at*:|<>\".txt":       "what.txt",
		strings.Repeat("a", 300): strings.Repeat("a", 255),
	} {
		assert.Equal(t, want, mimeparse.SanitizeFilename(in), in)
	}
}

func TestSanitizeHTML(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		`<p onclick="x()">hi</p>`:                                         `<p>hi</p>`,
		`<script>alert(1)</script>ok`:                                     `ok`,
		`<style>p{}</style><b>x</b>`:                                      `<b>x</b>`,
		`<a href="javascript:alert(1)">x</a>`:                             `<a>x</a>`,
		`<a href="https://e.example/?a=1&b=2" style="x">x</a>`:            `<a href="https://e.example/?a=1&amp;b=2">x</a>`,
		`<img src="http://track.example/p.gif" alt="a"><img src="cid:x">`: `<img alt="a" /><img src="cid:x" />`,
		`<iframe src="x"><p>in</p></iframe>after`:                         `after`,
		`<div><svg><script>x</script></svg>y</div>`:                       `<div>y</div>`,
		`<!-- c --><form><input value=1>t</form>`:                         `t`,
		`1 < 2 & "q"`:                           `1 &lt; 2 &amp; &#34;q&#34;`,
		`<script><script>x</script>y</script>z`: `yz`,
	}
	for in, want := range cases {
		assert.Equal(t, want, mimeparse.SanitizeHTML(in, 1<<20), in)
	}
	assert.LessOrEqual(t, len(mimeparse.SanitizeHTML(strings.Repeat("<p>abc</p>", 100), 25)), 25)
}

// TestSanitizeHTMLIsStable covers inputs the fuzzer found: sanitizing the
// output again must change nothing, and stray bytes must not shrink it.
func TestSanitizeHTMLIsStable(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"carriage return from a reference": "&#Xd",
		"carriage return in alt":           "<img alt=\"a&#13;b\" src=\"https://x.example/a.png\">",
		"invalid UTF-8 past the limit":     strings.Repeat("&", 300) + strings.Repeat("\x80", 4000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := mimeparse.SanitizeHTML(in, 4096)
			assert.Equal(t, out, mimeparse.SanitizeHTML(out, 4096), "sanitizing twice changes the output")
			assert.True(t, utf8.ValidString(out), "the output is valid UTF-8")
			assert.NotContains(t, out, "\r")
		})
	}
	// Each stray byte becomes U+FFFD (3 bytes), so this output reaches the limit.
	stray := mimeparse.SanitizeHTML(strings.Repeat("a\x80", 3000), 4096)
	assert.GreaterOrEqual(t, len(stray), 4096-utf8.UTFMax, "stray bytes must not cut the output far below the limit")
}
