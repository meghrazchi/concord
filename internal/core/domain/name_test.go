package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestNormalizeName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want string
	}{
		{"acme.com", "acme.com"},
		{"  Mail.ACME.com.  ", "mail.acme.com"},
		{"bücher.de", "xn--bcher-kva.de"},
		{"xn--bcher-kva.de", "xn--bcher-kva.de"},
		{"acme.co.uk", "acme.co.uk"},
		{"acme.test", "acme.test"},
		{"", ""},
		{"com", ""},
		{"co.uk", ""},
		{"github.io", ""},
		{"192.168.0.1", ""},
		{"acme..com", ""},
		{"-acme.com", ""},
		{"acme_corp.com", ""},
		{"acme.com/path", ""},
		{"user@acme.com", ""},
		{strings.Repeat("a", 64) + ".com", ""},
		{strings.Repeat("abcdefghi.", 26) + "com", ""},
		{strings.Repeat("a", 2000), ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeName(tt.in)
			if tt.want == "" {
				var ve *model.ValidationError
				require.ErrorAs(t, err, &ve)
				assert.Equal(t, "name", ve.Field)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPlatformHelpers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "concord.example", registrable("spf.concord.example."))
	assert.Equal(t, "localhost", registrable("localhost"))
	assert.True(t, within("concord.example", "concord.example"))
	assert.True(t, within("a.concord.example", "concord.example"))
	assert.False(t, within("notconcord.example", "concord.example"))
	assert.False(t, within("x", ""))
}

func FuzzNormalizeName(f *testing.F) {
	for _, s := range []string{"acme.com", "Bücher.DE.", "co.uk", "a..b", "xn--", "1.2.3.4"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got, err := NormalizeName(in)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		require.LessOrEqual(t, len(got), MaxNameLen)
		require.Equal(t, strings.ToLower(got), got)
		require.False(t, strings.HasSuffix(got, "."))
		again, err := NormalizeName(got)
		require.NoError(t, err, "normalized names stay valid")
		require.Equal(t, got, again, "normalization is idempotent")
	})
}
