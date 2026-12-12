//go:build integration

package transit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/meghrazchi/concord/internal/core/keys/transit"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

// openBaoImage is the OpenBao image of the integration tests, in dev mode:
// in-memory storage, unsealed, with a known root token.
const (
	openBaoImage = "openbao/openbao:2.4.1"
	devRootToken = "concord-integration-root"
)

var (
	openBaoAddress string
	keyCounter     atomic.Int64
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	container, err := testcontainers.Run(ctx, openBaoImage,
		testcontainers.WithExposedPorts("8200/tcp"),
		testcontainers.WithCmd("server", "-dev", "-dev-root-token-id="+devRootToken, "-dev-listen-address=0.0.0.0:8200"),
		testcontainers.WithEnv(map[string]string{
			"BAO_DEV_ROOT_TOKEN_ID":  devRootToken,
			"BAO_DEV_LISTEN_ADDRESS": "0.0.0.0:8200",
			"SKIP_SETCAP":            "true",
		}),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/v1/sys/health").WithPort("8200/tcp").WithStartupTimeout(2*time.Minute)),
	)
	if err == nil {
		openBaoAddress, err = container.PortEndpoint(ctx, "8200/tcp", "http")
	}
	if err == nil {
		err = enableTransit(ctx)
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "openbao container:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = testcontainers.TerminateContainer(container)
	os.Exit(code)
}

// adminRequest calls the OpenBao API with the root token.
func adminRequest(ctx context.Context, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openBaoAddress+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", devRootToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: HTTP %d", path, resp.StatusCode)
	}
	return nil
}

func enableTransit(ctx context.Context) error {
	return adminRequest(ctx, "/v1/sys/mounts/transit", map[string]string{"type": "transit"})
}

// newTransitKey creates a Transit key of its own, so managers made from
// different keys cannot open each other's ciphertexts.
func newTransitKey(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("concord-it-%d", keyCounter.Add(1))
	require.NoError(t, adminRequest(t.Context(), "/v1/transit/keys/"+name, map[string]string{"type": "aes256-gcm96"}))
	return name
}

func realManager(t *testing.T, keyName string) *transit.KeyManager {
	t.Helper()
	k, err := transit.New(transit.Config{
		Address: openBaoAddress, KeyName: keyName, StaticToken: devRootToken,
	}, nil)
	require.NoError(t, err)
	return k
}

func TestRealOpenBaoContract(t *testing.T) {
	t.Parallel()
	porttest.RunKeyManagerSuite(t, func(t *testing.T) ports.KeyManager {
		t.Helper()
		return realManager(t, newTransitKey(t))
	})
}

func TestRealOpenBaoRotationKeepsOldCiphertextsReadable(t *testing.T) {
	t.Parallel()
	name := newTransitKey(t)
	k := realManager(t, name)
	before, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	require.NoError(t, adminRequest(t.Context(), "/v1/transit/keys/"+name+"/rotate", map[string]string{}))
	after, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	assert.Contains(t, string(before), "vault:v1:")
	assert.Contains(t, string(after), "vault:v2:")
	for _, ct := range [][]byte{before, after} {
		got, err := k.Decrypt(t.Context(), ct, aad)
		require.NoError(t, err)
		assert.Equal(t, secret, got)
	}
}
