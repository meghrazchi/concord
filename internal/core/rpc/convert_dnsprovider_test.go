package rpc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// TestEveryDNSProviderErrorIsMapped guards the model codes and the proto
// enum against drifting apart: every enum value but UNSPECIFIED is the
// mapping of exactly the model code of the same name.
func TestEveryDNSProviderErrorIsMapped(t *testing.T) {
	t.Parallel()
	seen := map[corev1.DNSProviderError]bool{}
	for code, enum := range providerErrors {
		assert.True(t, code.Valid(), code)
		assert.Equal(t, "DNS_PROVIDER_ERROR_"+strings.ToUpper(string(code)), enum.String(), code)
		seen[enum] = true
	}
	for v := range corev1.DNSProviderError_name {
		e := corev1.DNSProviderError(v)
		if e != corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED {
			assert.True(t, seen[e], e.String())
		}
	}
}
