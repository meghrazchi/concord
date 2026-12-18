package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeDomain(t *testing.T) {
	t.Parallel()
	ok := [][2]string{
		{"Example.COM", "example.com"},
		{"example.com.", "example.com"},
		{" mail.example.org ", "mail.example.org"},
		{"bücher.example", "xn--bcher-kva.example"},
		{"xn--bcher-kva.example", "xn--bcher-kva.example"},
		{"ＥＸＡＭＰＬＥ.com", "example.com"},
	}
	for _, pair := range ok {
		in, want := pair[0], pair[1]
		got, err := NormalizeDomain(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{
		"", ".", "localhost", "exa mple.com", "-bad.example", "a..b", "foo_bar.example", strings.Repeat("a", 64) + ".com", "\xff.com", "xn--a.example", "0.\u00ad", "a.\u00ad.example",
		// x/net 0.65 rejects a trailing dot that IDNA mapping exposes (a soft hyphen after the dot); refusing the disguised dot is the safe choice
		"example.com.\u00ad",
	} {
		_, err := NormalizeDomain(bad)
		require.ErrorIs(t, err, ErrInvalid, bad)
	}
}

func TestNormalizeEmail(t *testing.T) {
	t.Parallel()
	ok := map[string]string{
		"ana@example.org":        "ana@example.org",
		"Ana.Silva@EXAMPLE.org":  "Ana.Silva@example.org",
		"ana+tag@bücher.example": "ana+tag@xn--bcher-kva.example",
	}
	for in, want := range ok {
		got, err := NormalizeEmail(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	bad := []string{
		"", "ana", "ana@", "@example.org", "Ana <ana@example.org>", "<ana@example.org>",
		"ana@example.org\r\nBcc: x@y.z", "ana@exa\x00mple.org", "ana@localhost", "ana@[127.0.0.1]",
		strings.Repeat("a", 65) + "@example.org", "a@" + strings.Repeat("b", 250) + ".com",
		"ana@example.org ", " ana@example.org", strings.Repeat("x", 2000), `"quoted local"@example.org`,
		"0@0.\u00ad", // a label emptied by IDNA mapping (found by FuzzNormalizeEmail)
	}
	for _, in := range bad {
		_, err := NormalizeEmail(in)
		require.ErrorIs(t, err, ErrInvalid, in)
	}
}

func TestParseMailbox(t *testing.T) {
	t.Parallel()
	name, addr, err := ParseMailbox(`"Acme Billing" <billing@ACME.com>`)
	require.NoError(t, err)
	assert.Equal(t, "Acme Billing", name)
	assert.Equal(t, "billing@acme.com", addr)

	name, addr, err = ParseMailbox("billing@acme.com")
	require.NoError(t, err)
	assert.Empty(t, name)
	assert.Equal(t, "billing@acme.com", addr)

	for _, bad := range []string{"", "Acme <billing>", "Acme <billing@acme.com>\r\nBcc: x@y.z", "x <a@localhost>", strings.Repeat("x", 2000)} {
		_, _, err := ParseMailbox(bad)
		require.ErrorIs(t, err, ErrInvalid, bad)
	}
}

func TestEmailDomain(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "example.org", EmailDomain("a@example.org"))
	assert.Equal(t, "example.org", EmailDomain(`"a@b"@example.org`))
	assert.Empty(t, EmailDomain("nope"))
}

func TestHeaderValidation(t *testing.T) {
	t.Parallel()
	require.NoError(t, ValidateHeaderValue("Receipt 1042 — thanks"))
	require.NoError(t, ValidateHeaderValue(""))
	for _, bad := range []string{"a\rb", "a\nb", "a\r\nBcc: x@y.z", "a\x00b", "\xff"} {
		require.ErrorIs(t, ValidateHeaderValue(bad), ErrInvalid, bad)
	}
	require.NoError(t, ValidateHeaderName("X-Concord-Tags"))
	require.NoError(t, ValidateHeaderName("List-Unsubscribe-Post"))
	for _, bad := range []string{"", "Bad Name", "Bad:Name", "Bad\nName", "Ünicode", strings.Repeat("X", 77)} {
		require.ErrorIs(t, ValidateHeaderName(bad), ErrInvalid, bad)
	}
}

func FuzzNormalizeEmail(f *testing.F) {
	for _, s := range []string{"ana@example.org", "Ana <ana@example.org>", "a@bücher.example", "a@b\r\nc", `"x y"@example.org`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, err := NormalizeEmail(in)
		if err != nil {
			return
		}
		if strings.ContainsAny(out, "\r\n\x00<>") || len(out) > MaxEmailLen {
			t.Fatalf("unsafe normalized address %q from %q", out, in)
		}
		again, err := NormalizeEmail(out)
		if err != nil || again != out {
			t.Fatalf("normalization is not idempotent: %q -> %q (%v)", out, again, err)
		}
	})
}

// FuzzNormalizeDomain checks that a normalized domain normalizes to itself
// (IDNA mapping can remove characters next to the trailing dot).
func FuzzNormalizeDomain(f *testing.F) {
	for _, s := range []string{"example.org", "Bücher.Example.", "0.\u00ad", "a..b", "xn--bcher-kva.example"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, err := NormalizeDomain(in)
		if err != nil {
			return
		}
		again, err := NormalizeDomain(out)
		if err != nil || again != out {
			t.Fatalf("normalization is not idempotent: %q -> %q (%v)", out, again, err)
		}
	})
}
