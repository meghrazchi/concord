package meili

import "time"

// TenantToken exposes the token signer to the tests.
func TenantToken(key []byte, keyUID, index, filter string, exp time.Time) (string, error) {
	return signTenantToken(key, keyUID, index, filter, exp)
}
