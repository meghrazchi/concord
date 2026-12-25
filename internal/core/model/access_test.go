package model_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestParseNetworksIsCanonical(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"any", "any"},
		{" 203.0.113.7 , 10.1.2.3/8 ", "203.0.113.7/32,10.0.0.0/8"},
		{"::ffff:192.0.2.1", "192.0.2.1/32"},
		{"2001:db8::1/32,2001:db8::/32", "2001:db8::/32"},
	}
	for _, tt := range tests {
		networks, err := model.ParseNetworks(tt.in)
		require.NoError(t, err, tt.in)
		assert.Equal(t, tt.want, model.FormatNetworks(networks))
	}
}

func TestParseNetworksRefusesBadLists(t *testing.T) {
	t.Parallel()
	tooMany := make([]string, model.MaxAllowedNetworks+1)
	for i := range tooMany {
		tooMany[i] = "10.0." + string(rune('0'+i/10)) + string(rune('0'+i%10)) + ".1"
	}
	for _, in := range []string{"", ",", "nope", "10.0.0.0/33", "fe80::1%eth0", "::ffff:10.0.0.0/104", "any,10.0.0.1", strings.Join(tooMany, ",")} {
		_, err := model.ParseNetworks(in)
		require.ErrorIs(t, err, model.ErrInvalid, in)
	}
}

func TestAllowsAddressFailsClosed(t *testing.T) {
	t.Parallel()
	networks, err := model.ParseNetworks("10.0.0.0/8,2001:db8::/32")
	require.NoError(t, err)
	rules := model.AccessRules{AllowedNetworks: networks}
	for _, allowed := range []string{"10.9.9.9", "::ffff:10.1.1.1", "2001:db8::5"} {
		assert.True(t, rules.AllowsAddress(allowed), allowed)
	}
	for _, refused := range []string{"", "junk", "11.0.0.1", "2001:db9::1"} {
		assert.False(t, rules.AllowsAddress(refused), refused)
	}
	assert.True(t, model.AccessRules{}.AllowsAddress(""), "no allowlist restricts nothing")
}
