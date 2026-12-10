package model

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalDeviceLabel(t *testing.T) {
	t.Parallel()
	got, err := CanonicalDeviceLabel("  Ana's iPhone  ")
	require.NoError(t, err)
	assert.Equal(t, "Ana's iPhone", got)

	for _, bad := range []string{"", "   ", "tab\there", strings.Repeat("x", MaxDeviceLabelLen+1), "\xff"} {
		_, err := CanonicalDeviceLabel(bad)
		assert.Error(t, err, "%q", bad)
	}
}

func FuzzCanonicalDeviceLabel(f *testing.F) {
	for _, seed := range []string{"Thunderbird", "  laptop ", "ü phone", "a\x00b", strings.Repeat("y", 64), "\xff"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, err := CanonicalDeviceLabel(in)
		if err != nil {
			return
		}
		again, err := CanonicalDeviceLabel(out)
		if err != nil || again != out {
			t.Fatalf("not idempotent: %q -> %q -> %q (%v)", in, out, again, err)
		}
		if out == "" || !utf8.ValidString(out) || utf8.RuneCountInString(out) > MaxDeviceLabelLen {
			t.Fatalf("bad output %q", out)
		}
		if strings.IndexFunc(out, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			t.Fatalf("output has a control character: %q", out)
		}
	})
}
