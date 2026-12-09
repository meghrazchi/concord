package libdnszone_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/dnszone/libdnszone"
)

func TestQuoteTXT(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `""`, libdnszone.QuoteTXT(""))
	assert.Equal(t, `"v=spf1 -all"`, libdnszone.QuoteTXT("v=spf1 -all"))
	assert.Equal(t, `"a\"b\\c"`, libdnszone.QuoteTXT(`a"b\c`))
	long := strings.Repeat("x", 300)
	assert.Equal(t, `"`+strings.Repeat("x", 255)+`" "`+strings.Repeat("x", 45)+`"`, libdnszone.QuoteTXT(long))
}

func TestUnquoteTXT(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`"abc" "def"`: "abcdef",
		`abc" "def`:   "abcdef", // the module strips the outer quotes
		`plain text`:  "plain text",
		`"a\"b"`:      `a"b`,
		`"open`:       "open",
		`"a" junk`:    `"a" junk`,
		`"a" "b`:      "ab",
	} {
		assert.Equal(t, want, libdnszone.UnquoteTXT(in), in)
	}
}

// FuzzTXTRoundTrip checks that every TXT value Concord writes (printable
// text without quotes or backslashes: SPF, DKIM, DMARC, tokens) survives
// quoting, the Hetzner module's outer-quote trim, and unquoting.
func FuzzTXTRoundTrip(f *testing.F) {
	for _, s := range []string{"", "v=spf1 include:spf.example ~all", strings.Repeat("k", 600), "concord-verify=abc"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		if strings.ContainsAny(text, "\"\\") {
			t.Skip()
		}
		q := libdnszone.QuoteTXT(text)
		for chunk := range strings.SplitSeq(q, `" "`) {
			if len(strings.Trim(chunk, `"`)) > 255 {
				t.Fatalf("chunk longer than 255 bytes: %q", chunk)
			}
		}
		if got := libdnszone.UnquoteTXT(q); got != text {
			t.Fatalf("quoted round trip: %q -> %q -> %q", text, q, got)
		}
		trimmed := strings.Trim(q, `"`)
		if text != "" && strings.TrimSpace(text) == text {
			if got := libdnszone.UnquoteTXT(trimmed); got != text {
				t.Fatalf("trimmed round trip: %q -> %q -> %q", text, trimmed, got)
			}
		}
	})
}
