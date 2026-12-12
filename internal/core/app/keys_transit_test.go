package app_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	keyslocal "github.com/meghrazchi/concord/internal/core/keys/local"
)

// devKeyring is the throwaway development keyring of deploy/compose.
const devKeyring = "v1:Y29uY29yZC1kZXYta2VrLW5vdC1mb3ItcHJvZCEhISE="

// transitConfig selects the transit driver against address with a static
// token (development), keeping devKeyring as the legacy keyring.
func transitConfig(address string) app.Config {
	cfg := memoryConfig()
	cfg.KeysDriver = "transit"
	cfg.KeysLocalKEKs = devKeyring
	cfg.KeysTransitAddr, cfg.KeysTransitKeyName, cfg.KeysTransitToken = address, "concord-kek", "dev-token"
	return cfg
}

func TestBuildTransitKeysOpensLocalCiphertexts(t *testing.T) {
	t.Parallel()
	openbao := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no Transit call is expected for a local ciphertext", http.StatusTeapot)
	}))
	t.Cleanup(openbao.Close)

	drivers, err := app.Build(t.Context(), transitConfig(openbao.URL), nil)
	require.NoError(t, err)
	require.NotNil(t, drivers.Keys)

	oldKeys, err := keyslocal.New(devKeyring)
	require.NoError(t, err)
	sealed, err := oldKeys.Encrypt(t.Context(), []byte("dkim"), []byte("org_a"))
	require.NoError(t, err)
	got, err := drivers.Keys.Decrypt(t.Context(), sealed, []byte("org_a"))
	require.NoError(t, err)
	assert.Equal(t, []byte("dkim"), got, "the keyring that sealed it before the switch still opens it")
}
