package transit_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/keys/local"
	"github.com/meghrazchi/concord/internal/core/keys/transit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

var (
	secret = []byte("-----BEGIN PRIVATE KEY----- test material, not a real key")
	aad    = []byte("org_a||dom_1")
)

// config returns a configuration for f that logs in with a service account
// token file.
func config(t *testing.T, fake *fakeTransit) transit.Config {
	t.Helper()
	jwtPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(jwtPath, []byte(fakeJWT+"\n"), 0o600))
	return transit.Config{
		Address: fake.srv.URL, Mount: fakeMount, KeyName: fakeKeyName,
		AuthRole: fakeAuthRole, JWTPath: jwtPath,
		MaxAttempts: 3, RetryBackoff: time.Millisecond, Timeout: 2 * time.Second,
	}
}

func newManager(t *testing.T, cfg transit.Config) *transit.KeyManager {
	t.Helper()
	k, err := transit.New(cfg, nil)
	require.NoError(t, err)
	return k
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunKeyManagerSuite(t, func(t *testing.T) ports.KeyManager {
		t.Helper()
		fake := newFakeTransit(t)
		return newManager(t, config(t, fake))
	})
}

func TestContractWithStaticToken(t *testing.T) {
	t.Parallel()
	porttest.RunKeyManagerSuite(t, func(t *testing.T) ports.KeyManager {
		t.Helper()
		fake := newFakeTransit(t)
		return newManager(t, transit.Config{
			Address: fake.srv.URL, KeyName: fakeKeyName, StaticToken: fake.currentToken(), RetryBackoff: time.Millisecond,
		})
	})
}

func TestOnlyDataKeysLeaveTheProcess(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	sealed, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	_, err = k.Decrypt(t.Context(), sealed, aad)
	require.NoError(t, err)

	bodies := fake.allBodies()
	assert.NotContains(t, bodies, string(secret))
	assert.NotContains(t, bodies, base64.StdEncoding.EncodeToString(secret))
	assert.NotContains(t, bodies, string(aad))
	assert.Equal(t, 1, fake.count(fake.path("encrypt")))
	assert.Equal(t, 1, fake.count(fake.path("decrypt")))
	assert.Equal(t, 1, fake.loginCount(), "one login serves both calls")
	assert.Contains(t, string(sealed), "vault:v1:", "the wrapped key names the Transit key version")
}

func TestRotationKeepsOldCiphertextsReadable(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t) // starts at v1 after its own rotate; rotate once more below
	k := newManager(t, config(t, fake))
	before, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	fake.rotate(t)
	after, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	assert.Contains(t, string(before), "vault:v1:")
	assert.Contains(t, string(after), "vault:v2:", "new ciphertexts use the latest key version")
	for _, sealed := range [][]byte{before, after} {
		got, err := k.Decrypt(t.Context(), sealed, aad)
		require.NoError(t, err)
		assert.Equal(t, secret, got)
	}
}

func TestLocalCiphertextsDecryptUnderTransitDuringMigration(t *testing.T) {
	t.Parallel()
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	keyring := "v1:" + base64.StdEncoding.EncodeToString(raw)
	oldDriver, err := local.New(keyring)
	require.NoError(t, err)
	sealedByLocal, err := oldDriver.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	fake := newFakeTransit(t)
	cfg := config(t, fake)
	cfg.Legacy = oldDriver
	k := newManager(t, cfg)

	got, err := k.Decrypt(t.Context(), sealedByLocal, aad)
	require.NoError(t, err)
	assert.Equal(t, secret, got, "read old")
	assert.Zero(t, fake.count(fake.path("decrypt")), "local envelopes never reach OpenBao")
	_, err = k.Decrypt(t.Context(), sealedByLocal, []byte("other"))
	require.ErrorIs(t, err, model.ErrInvalid, "the old associated data binding still holds")

	fresh, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	assert.NotEqual(t, byte(1), fresh[0], "write new: new envelopes are transit envelopes")
	_, err = oldDriver.Decrypt(t.Context(), fresh, aad)
	require.ErrorIs(t, err, model.ErrInvalid)

	noLegacy := newManager(t, config(t, fake))
	_, err = noLegacy.Decrypt(t.Context(), sealedByLocal, aad)
	require.ErrorIs(t, err, model.ErrInvalid, "without a legacy keyring old envelopes are refused")
}

func TestMalformedCiphertextsAreInvalid(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	good, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	header := func(wrappedLen uint16, wrapped string) []byte {
		h := binary.BigEndian.AppendUint16([]byte{2}, wrappedLen)
		return append(h, wrapped...)
	}
	flipped := append([]byte(nil), good...)
	flipped[len(flipped)-1] ^= 1
	retargeted := append([]byte(nil), good...)
	retargeted[len(retargeted)-20] ^= 1
	cases := map[string][]byte{
		"empty":              {},
		"unknown format":     {9, 0, 1, 'x'},
		"short header":       {2, 0},
		"zero wrapped":       header(0, ""),
		"huge wrapped":       header(65535, "vault:v1:x"),
		"no payload":         append(header(10, "vault:v1:xx"), make([]byte, 20)...),
		"no version":         append(header(8, "notvault"), make([]byte, 40)...),
		"tampered payload":   flipped,
		"tampered body":      retargeted,
		"local without ring": append([]byte{1}, make([]byte, 80)...),
	}
	for name, sealed := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := k.Decrypt(t.Context(), sealed, aad)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
	_, err = k.Decrypt(t.Context(), good, aad)
	require.NoError(t, err, "the untouched ciphertext still opens")
}

func TestTransientServerErrorsAreRetried(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	fake.failNext(fake.path("encrypt"), http.StatusServiceUnavailable, http.StatusBadGateway)
	sealed, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	assert.Equal(t, 3, fake.count(fake.path("encrypt")))

	fake.failNext(fake.path("decrypt"), http.StatusInternalServerError)
	got, err := k.Decrypt(t.Context(), sealed, aad)
	require.NoError(t, err)
	assert.Equal(t, secret, got)
}

func TestPersistentServerErrorsAreUnavailableAfterBoundedAttempts(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	fake.failNext(fake.path("encrypt"), 503, 503, 503, 503, 503)
	_, err := k.Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, 3, fake.count(fake.path("encrypt")), "MaxAttempts bounds the attempts")
	assert.NotContains(t, err.Error(), fake.srv.URL, "errors do not echo the address")
	assert.NotContains(t, err.Error(), fake.currentToken(), "errors do not echo the token")
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	cfg := config(t, fake)
	cfg.StaticToken, cfg.AuthRole = fake.currentToken(), ""
	k := newManager(t, cfg)
	sealed, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	fake.failNext(fake.path("encrypt"), http.StatusTooManyRequests)
	_, err = k.Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Equal(t, 2, fake.count(fake.path("encrypt")), "one initial call plus one rejected call, no retry")

	fake.failNext(fake.path("decrypt"), http.StatusNotFound)
	_, err = k.Decrypt(t.Context(), sealed, aad)
	require.ErrorIs(t, err, model.ErrUnavailable, "a missing key is an operator problem, not a corrupt ciphertext")
	assert.Equal(t, 1, fake.count(fake.path("decrypt")))

	fake.revokeToken(t)
	_, err = k.Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable, "a static token that OpenBao refuses cannot be replaced")
}

func TestRevokedTokenTriggersOneRelogin(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	_, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	require.Equal(t, 1, fake.loginCount())

	fake.revokeToken(t)
	_, err = k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	assert.Equal(t, 2, fake.loginCount(), "a refused token is replaced by logging in again")
}

func TestLoginFailures(t *testing.T) {
	t.Parallel()
	t.Run("wrong role is refused without retry", func(t *testing.T) {
		t.Parallel()
		fake := newFakeTransit(t)
		cfg := config(t, fake)
		cfg.AuthRole = "other"
		_, err := newManager(t, cfg).Encrypt(t.Context(), secret, aad)
		require.ErrorIs(t, err, model.ErrUnavailable)
		assert.Equal(t, 1, fake.count(fakeLoginPath))
	})
	t.Run("missing service account token", func(t *testing.T) {
		t.Parallel()
		fake := newFakeTransit(t)
		cfg := config(t, fake)
		cfg.JWTPath = filepath.Join(t.TempDir(), "absent")
		_, err := newManager(t, cfg).Encrypt(t.Context(), secret, aad)
		require.ErrorIs(t, err, model.ErrUnavailable)
		assert.Zero(t, fake.count(fakeLoginPath))
	})
	t.Run("answer without a token", func(t *testing.T) {
		t.Parallel()
		fake := newFakeTransit(t)
		fake.badAnswers[fakeLoginPath] = `{"auth":{}}`
		_, err := newManager(t, config(t, fake)).Encrypt(t.Context(), secret, aad)
		require.ErrorIs(t, err, model.ErrUnavailable)
		assert.Equal(t, 1, fake.count(fakeLoginPath), "an unusable answer is not retried")
	})
}

func TestUnusableAnswersAreUnavailable(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ operation, body string }{
		"encrypt not json":      {"encrypt", "<html>"},
		"encrypt no version":    {"encrypt", `{"data":{"ciphertext":"plain"}}`},
		"decrypt not json":      {"decrypt", "nope"},
		"decrypt not base64":    {"decrypt", `{"data":{"plaintext":"!!"}}`},
		"decrypt wrong key len": {"decrypt", `{"data":{"plaintext":"AAAA"}}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeTransit(t)
			k := newManager(t, config(t, fake))
			good, err := k.Encrypt(t.Context(), secret, aad)
			require.NoError(t, err)
			fake.badAnswers[fake.path(tc.operation)] = tc.body
			if tc.operation == "encrypt" {
				_, err = k.Encrypt(t.Context(), secret, aad)
			} else {
				_, err = k.Decrypt(t.Context(), good, aad)
			}
			require.ErrorIs(t, err, model.ErrUnavailable)
			assert.Equal(t, 2-btoi(tc.operation == "decrypt"), fake.count(fake.path(tc.operation)), "no retry of an unusable answer")
		})
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestSlowServerTimesOut(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	cfg := config(t, fake)
	cfg.Timeout, cfg.MaxAttempts = 50*time.Millisecond, 2
	fake.delay[fake.path("encrypt")] = 300 * time.Millisecond
	_, err := newManager(t, cfg).Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestUnreachableServerIsUnavailable(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	cfg := config(t, fake)
	fake.srv.Close()
	_, err := newManager(t, cfg).Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.NotContains(t, err.Error(), fake.srv.URL)
}

func TestCancelledContext(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	k := newManager(t, config(t, fake))
	sealed, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = k.Encrypt(ctx, secret, aad)
	require.ErrorIs(t, err, context.Canceled)
	_, err = k.Decrypt(ctx, sealed, aad)
	require.ErrorIs(t, err, context.Canceled)

	cfg := config(t, fake)
	fake.failNext(fake.path("encrypt"), 503, 503, 503)
	cfg.RetryBackoff = time.Hour
	ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = newManager(t, cfg).Encrypt(ctx, secret, aad)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a caller's deadline ends the backoff wait")
}

func TestTLSWithInternalCA(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	tlsServer := httptest.NewTLSServer(fake.srv.Config.Handler)
	t.Cleanup(tlsServer.Close)
	cfg := config(t, fake)
	cfg.Address = tlsServer.URL

	_, err := newManager(t, cfg).Encrypt(t.Context(), secret, aad)
	require.ErrorIs(t, err, model.ErrUnavailable, "an unknown CA is not trusted")

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pemOf(tlsServer.Certificate().Raw)
	require.NoError(t, os.WriteFile(caFile, pemBytes, 0o600))
	cfg.CAFile = caFile
	k := newManager(t, cfg)
	sealed, err := k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)
	got, err := k.Decrypt(t.Context(), sealed, aad)
	require.NoError(t, err)
	assert.Equal(t, secret, got)

	cfg.CAFile = filepath.Join(t.TempDir(), "absent.pem")
	_, err = transit.New(cfg, nil)
	require.ErrorIs(t, err, transit.ErrConfig)
	junk := filepath.Join(t.TempDir(), "junk.pem")
	require.NoError(t, os.WriteFile(junk, []byte("not pem"), 0o600))
	cfg.CAFile = junk
	_, err = transit.New(cfg, nil)
	require.ErrorIs(t, err, transit.ErrConfig)
}

func TestConfigValidation(t *testing.T) {
	t.Parallel()
	valid := transit.Config{Address: "https://openbao.platform.svc:8200", KeyName: "concord-kek", AuthRole: "concord-core"}
	require.NoError(t, valid.Validate())
	cases := map[string]func(*transit.Config){
		"no address":       func(c *transit.Config) { c.Address = "" },
		"bad scheme":       func(c *transit.Config) { c.Address = "ftp://x" },
		"credentials":      func(c *transit.Config) { c.Address = "https://user:pw@x" },
		"no key name":      func(c *transit.Config) { c.KeyName = "" },
		"key with slash":   func(c *transit.Config) { c.KeyName = "a/b" },
		"mount traversal":  func(c *transit.Config) { c.Mount = "../sys" },
		"no auth":          func(c *transit.Config) { c.AuthRole = "" },
		"bad auth mount":   func(c *transit.Config) { c.AuthMount = "a b" },
		"negative timeout": func(c *transit.Config) { c.Timeout = -time.Second },
		"too many tries":   func(c *transit.Config) { c.MaxAttempts = 11 },
		"negative tries":   func(c *transit.Config) { c.MaxAttempts = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := valid
			mutate(&cfg)
			require.ErrorIs(t, cfg.Validate(), transit.ErrConfig)
			_, err := transit.New(cfg, nil)
			require.ErrorIs(t, err, transit.ErrConfig)
		})
	}
	nested := valid
	nested.Mount = "team/transit"
	require.NoError(t, nested.Validate(), "a nested mount path is allowed")
}

func TestMetricsCarryOperationAndOutcomeOnly(t *testing.T) {
	t.Parallel()
	fake := newFakeTransit(t)
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	k, err := transit.New(config(t, fake), meter)
	require.NoError(t, err)
	fake.failNext(fake.path("encrypt"), http.StatusServiceUnavailable)
	_, err = k.Encrypt(t.Context(), secret, aad)
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	seen := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			require.Equal(t, "concord_keys_transit_request_duration_seconds", m.Name)
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			for _, dp := range hist.DataPoints {
				assert.Equal(t, 2, dp.Attributes.Len(), "no key, token or organization labels")
				operation, _ := dp.Attributes.Value("operation")
				outcome, _ := dp.Attributes.Value("outcome")
				seen[operation.AsString()+"/"+outcome.AsString()] += dp.Count
			}
		}
	}
	assert.Equal(t, map[string]uint64{"login/ok": 1, "encrypt/server_error": 1, "encrypt/ok": 1}, seen)
}
