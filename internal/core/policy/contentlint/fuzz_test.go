package contentlint_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
)

// checkInvariants asserts what every report must satisfy: known codes,
// positive counts, the score equal to the sum of the distinct weights, and
// a deterministic result.
func checkInvariants(t *testing.T, raw []byte) {
	t.Helper()
	report, err := contentlint.Lint(t.Context(), raw, contentlint.Options{Now: now})
	require.NoError(t, err)
	sum := 0.0
	seen := map[contentlint.Code]bool{}
	for _, f := range report.Findings {
		rule, ok := contentlint.Lookup(f.Code)
		require.True(t, ok, "unknown code %s", f.Code)
		assert.InDelta(t, rule.Weight, f.Weight, 0)
		assert.Positive(t, f.Count)
		assert.False(t, seen[f.Code], "duplicate finding %s", f.Code)
		seen[f.Code] = true
		sum += f.Weight
	}
	assert.InDelta(t, sum, report.Score, 1e-9)
	again, err := contentlint.Lint(t.Context(), raw, contentlint.Options{Now: now})
	require.NoError(t, err)
	assert.Equal(t, report, again, "lint is deterministic")
}

func FuzzLint(f *testing.F) {
	f.Add(clean().bytes())
	f.Add([]byte("From: a@example.com\r\n\r\nhello"))
	f.Add([]byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n<a href=x>y</a>\r\n--b--"))
	f.Add([]byte("Content-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\nPGEgaHJlZj0iaHR0cDovLzEuMi4zLjQiPng8L2E+"))
	f.Add([]byte("garbage"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkInvariants(t, raw)
	})
}

// FuzzHTML fuzzes the HTML and link extraction inside a well-formed
// message.
func FuzzHTML(f *testing.F) {
	for _, s := range []string{
		cleanHTML,
		`<a href="https://evil.example.net">paypal.com</a>`,
		`<div style="display:none"><a href="https://x.example">x</a></div>`,
		`<img src="data:image/png;base64,AA" width=1 height=1>`,
		`<a href="java&#x09;script:x">`, `<a href="http://0x7f.1/">`, `<a href="https://xn--pypal-4ve.com/">`,
		`<p style="font-size:0;opacity:0;max-height:0;overflow:hidden">`, `<script><a href=x></script>`,
		"</a></b><a>", "<<<>>>", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		d := clean()
		d.html = strings.ReplaceAll(body, "--alt", "")
		checkInvariants(t, d.bytes())
	})
}
