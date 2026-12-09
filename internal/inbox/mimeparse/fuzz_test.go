package mimeparse_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
)

// FuzzParse asserts the parse bounds hold for any input: no panic, Text and
// HTML within MaxTextBytes and valid UTF-8, at most MaxAttachments
// attachments, each within MaxPartBytes and sized as reported, and decoded
// bytes in total within MaxTotalBytes.
func FuzzParse(f *testing.F) {
	f.Add([]byte("Subject: x\r\n\r\nbody"))
	f.Add([]byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nx\r\n--b--\r\n"))
	f.Add([]byte("Content-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n=E9=\r\n"))
	f.Add([]byte("Content-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nJVBE\r\nRi0x\r\n"))
	lim := mimeparse.Limits{MaxDepth: 4, MaxParts: 20, MaxHeaderBytes: 2048, MaxPartBytes: 4096, MaxTotalBytes: 8192, MaxTextBytes: 1024, MaxAttachments: 5}
	f.Fuzz(func(t *testing.T, raw []byte) {
		parsed := mimeparse.Parse(raw, lim)
		if len(parsed.Text) > lim.MaxTextBytes || len(parsed.HTML) > lim.MaxTextBytes {
			t.Fatalf("body above the text bound: %d %d", len(parsed.Text), len(parsed.HTML))
		}
		if !utf8.ValidString(parsed.Text) || !utf8.ValidString(parsed.HTML) {
			t.Fatal("body is not valid UTF-8")
		}
		if len(parsed.Attachments) > lim.MaxAttachments {
			t.Fatalf("%d attachments", len(parsed.Attachments))
		}
		var total int64
		for _, a := range parsed.Attachments {
			if int64(len(a.Data)) != a.Size || a.Size > lim.MaxPartBytes {
				t.Fatalf("attachment size %d/%d", len(a.Data), a.Size)
			}
			if strings.ContainsAny(a.Filename, "/\\\x00\r\n") || len(a.Filename) > 255 {
				t.Fatalf("unsafe filename %q", a.Filename)
			}
			total += a.Size
		}
		if total > lim.MaxTotalBytes {
			t.Fatalf("total %d", total)
		}
		for k, v := range parsed.Headers {
			if len(v) > 4096 || !utf8.ValidString(v) {
				t.Fatalf("header %s unbounded or invalid", k)
			}
		}
	})
}

// FuzzSanitizeHTML asserts the output stays bounded, never contains a
// script element, an event handler or a javascript: URL, and that
// sanitizing again changes nothing.
func FuzzSanitizeHTML(f *testing.F) {
	for _, s := range []string{`<p onclick=x>a</p>`, `<script>x</script>`, `<a href="javascript:x">`, `<img src=cid:a>`, `<<p>>`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := mimeparse.SanitizeHTML(in, 4096)
		if len(out) > 4096 {
			t.Fatalf("output %d bytes", len(out))
		}
		low := strings.ToLower(out)
		for _, bad := range []string{"<script", "<style", "<iframe", "<form", `href="javascript:`, `src="javascript:`} {
			if strings.Contains(low, bad) {
				t.Fatalf("output %q contains %q", out, bad)
			}
		}
		if attrLike(low) {
			t.Fatalf("output %q has an event handler attribute", out)
		}
		if again := mimeparse.SanitizeHTML(out, 4096); len(out) < 4000 && again != out {
			t.Fatalf("not stable: %q -> %q", out, again)
		}
	})
}

// attrLike reports whether " on" appears inside a tag (an attribute), not
// in text.
func attrLike(text string) bool {
	inTag, inQuote := false, false
	for i := range len(text) {
		switch {
		case inQuote:
			inQuote = text[i] != '"'
		case text[i] == '"' && inTag:
			inQuote = true
		case text[i] == '<':
			inTag = true
		case text[i] == '>':
			inTag = false
		case text[i] == ' ' && inTag && strings.HasPrefix(text[i:], " on"):
			return true
		}
	}
	return false
}
