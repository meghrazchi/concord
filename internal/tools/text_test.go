package tools_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

func TestSanitizeText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, want string
		limit          int
	}{
		{"plain", "hello", "hello", 0},
		{"html", "<p>Hi &amp; bye</p><script>evil()</script><style>x{}</style>ok", "Hi & bye\nok", 0},
		{"head and title hidden", "<html><head><title>T</title></head><body>B<br/>C</body></html>", "B\nC", 0},
		{"controls and bidi", "a\x00b\u202ec\u200bd\r\ne", "abcd\ne", 0},
		{"blank lines collapsed", "a\n\n\n\n\nb\tc", "a\n\nb\tc", 0},
		{"invalid utf8", "a\xffb", "a�b", 0},
		{"capped", "abcdef", "abc [truncated]", 3},
		{"plain lt", "1 < 2", "1 < 2", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tools.SanitizeText(tc.in, tc.limit))
		})
	}
	long := strings.Repeat("x", 100*tools.MaxUntrustedChars)
	assert.Len(t, tools.SanitizeText(long, 0), tools.MaxUntrustedChars+len(" [truncated]"))
}

func FuzzSanitizeText(f *testing.F) {
	for _, s := range []string{"", "<b>x</b>", "a\x00\u202e", "<script>", "&lt;b&gt;", strings.Repeat("é", 50)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := tools.SanitizeText(s, 40)
		if !utf8.ValidString(out) {
			t.Fatalf("invalid UTF-8 output")
		}
		if n := utf8.RuneCountInString(out); n > 40+len(" [truncated]") {
			t.Fatalf("output of %d runes exceeds the cap", n)
		}
		for _, r := range out {
			if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f || r == '\u202e') {
				t.Fatalf("control character %U in output", r)
			}
		}
	})
}

func TestCanonicalAndHash(t *testing.T) {
	t.Parallel()
	a := tools.ArgsSHA256(json.RawMessage(`{"b":1,"a":{"y":"<x>","x":1.50}}`))
	b := tools.ArgsSHA256(json.RawMessage(" {\"a\":{\"x\":1.50,\"y\":\"<x>\"},\n\"b\":1}"))
	assert.Equal(t, a, b, "key order and whitespace do not matter")
	assert.Len(t, a, 64)
	// Byte-exact: key order, number spelling and HTML characters are preserved.
	got := tools.Canonical(json.RawMessage(`{"b":1,"a":{"y":"<x>","x":1.50}}`))
	assert.True(t, bytes.Equal([]byte(`{"a":{"x":1.50,"y":"<x>"},"b":1}`), got), "got %s", got)
	assert.Equal(t, "{}", string(tools.Canonical(nil)))
	assert.Equal(t, "{", string(tools.Canonical(json.RawMessage("{"))), "invalid JSON is hashed raw")
	assert.Equal(t, "{} {}", string(tools.Canonical(json.RawMessage("{} {}"))))
	assert.NotEqual(t, tools.ArgsSHA256(json.RawMessage(`{"a":1}`)), tools.ArgsSHA256(json.RawMessage(`{"a":2}`)))
}

func FuzzCanonical(f *testing.F) {
	for _, s := range []string{`{}`, `{"b":1,"a":[1,2,{"z":null}]}`, `"x"`, `{`, `1e400`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c := tools.Canonical(json.RawMessage(s))
		if json.Valid([]byte(s)) {
			if !json.Valid(c) {
				t.Fatalf("canonical form of valid JSON is invalid: %q", c)
			}
			if again := tools.Canonical(c); !bytes.Equal(again, c) {
				t.Fatalf("not idempotent: %q then %q", c, again)
			}
		}
	})
}

func TestRequestID(t *testing.T) {
	t.Parallel()
	h := http.Header{}
	h.Set(tools.RequestIDHeader, "abc-123_x.y")
	assert.Equal(t, "abc-123_x.y", tools.RequestID(h))
	for _, bad := range []string{"", "has space", strings.Repeat("a", 129), "semi;colon"} {
		h.Set(tools.RequestIDHeader, bad)
		id := tools.RequestID(h)
		assert.True(t, strings.HasPrefix(id, "req_"), bad)
		assert.Len(t, id, 36)
	}
	first, second := tools.NewRequestID(), tools.NewRequestID()
	assert.NotEqual(t, first, second)
}

func TestAsToolError(t *testing.T) {
	t.Parallel()
	limited := reason.NewError(reason.RateLimited, "Budget exhausted.", map[string]string{"retry_after": "60"})
	badRetry := reason.NewError(reason.RateLimited, "", map[string]string{"retry_after": "soon"})
	cases := []struct {
		name  string
		err   error
		r     reason.Reason
		fix   string
		retry int
	}{
		{"nil", nil, "", "", 0},
		{"tool error", tools.NewToolError(reason.NotFound, "gone"), reason.NotFound, "gone", 0},
		{"wrapped core", fmt.Errorf("x: %w", reason.Errorf(reason.DomainNotAligned, "use acme.com")), reason.DomainNotAligned, "use acme.com", 0},
		{"internal message hidden", reason.Errorf(reason.Internal, "pq: relation missing"), reason.Internal, reason.MustInfo(reason.Internal).Fix, 0},
		{"bare connect", connect.NewError(connect.CodeUnavailable, errors.New("dial tcp 10.0.0.1")), reason.Unavailable, reason.MustInfo(reason.Unavailable).Fix, 0},
		{"retry after", limited, reason.RateLimited, "Budget exhausted.", 60},
		{"bad retry after", badRetry, reason.RateLimited, reason.MustInfo(reason.RateLimited).Fix, 0},
		{"plain error", errors.New("boom"), reason.Internal, reason.MustInfo(reason.Internal).Fix, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			te := tools.AsToolError(tc.err)
			if tc.err == nil {
				assert.Nil(t, te)
				return
			}
			require.NotNil(t, te)
			assert.Equal(t, tc.r, te.Reason)
			assert.Equal(t, tc.fix, te.Fix)
			assert.Equal(t, tc.retry, te.RetryAfter)
			assert.Equal(t, string(tc.r)+": "+tc.fix, te.Error())
		})
	}
}
