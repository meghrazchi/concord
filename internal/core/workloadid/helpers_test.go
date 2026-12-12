package workloadid_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

const (
	testIssuer    = "https://kubernetes.default.svc.cluster.local"
	testAudience  = "concord-core"
	testNamespace = "concord"
	testDomain    = "cluster.local"
)

// signer signs tokens like the cluster's service account issuer.
type signer struct {
	keyID string
	key   crypto.Signer
}

func newRSASigner(t *testing.T, keyID string) signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return signer{keyID: keyID, key: key}
}

func newECSigner(t *testing.T, keyID string) signer {
	t.Helper()
	return newECSignerOn(t, keyID, elliptic.P256())
}

func newECSignerOn(t *testing.T, keyID string, curve elliptic.Curve) signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	require.NoError(t, err)
	return signer{keyID: keyID, key: key}
}

func (s signer) method() jwt.SigningMethod {
	if _, ok := s.key.(*rsa.PrivateKey); ok {
		return jwt.SigningMethodRS256
	}
	if key, ok := s.key.(*ecdsa.PrivateKey); ok && key.Curve == elliptic.P384() {
		return jwt.SigningMethodES384
	}
	return jwt.SigningMethodES256
}

// jwk is the JWKS entry of the signer's public key.
func (s signer) jwk() map[string]string {
	switch key := s.key.Public().(type) {
	case *rsa.PublicKey:
		return map[string]string{
			"kty": "RSA", "kid": s.keyID, "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}
	case *ecdsa.PublicKey:
		point, err := key.Bytes() // 0x04 || X || Y
		if err != nil {
			panic(err)
		}
		size := (len(point) - 1) / 2
		return map[string]string{
			"kty": "EC", "kid": s.keyID, "use": "sig", "crv": key.Curve.Params().Name,
			"x": base64.RawURLEncoding.EncodeToString(point[1 : 1+size]),
			"y": base64.RawURLEncoding.EncodeToString(point[1+size:]),
		}
	}
	panic("unsupported key")
}

// tokenSpec describes a projected token; the zero value is a valid one for
// the concord-api service account at testNow.
type tokenSpec struct {
	issuer         string
	audience       string
	namespace      string
	serviceAccount string
	subject        string
	expiresIn      time.Duration
	notBefore      time.Duration // offset of nbf from now; zero omits it
	omitKubernetes bool
	keyID          *string // nil uses the signer's
}

var testNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func (s signer) token(t *testing.T, spec tokenSpec) string {
	t.Helper()
	spec.issuer = orDefault(spec.issuer, testIssuer)
	spec.audience = orDefault(spec.audience, testAudience)
	spec.namespace = orDefault(spec.namespace, testNamespace)
	spec.serviceAccount = orDefault(spec.serviceAccount, "concord-api")
	spec.subject = orDefault(spec.subject, "system:serviceaccount:"+spec.namespace+":"+spec.serviceAccount)
	if spec.expiresIn == 0 {
		spec.expiresIn = 10 * time.Minute
	}
	claims := jwt.MapClaims{
		"iss": spec.issuer, "aud": []string{spec.audience}, "sub": spec.subject,
		"iat": testNow.Unix(), "exp": testNow.Add(spec.expiresIn).Unix(),
	}
	if spec.notBefore != 0 {
		claims["nbf"] = testNow.Add(spec.notBefore).Unix()
	}
	if !spec.omitKubernetes {
		claims["kubernetes.io"] = map[string]any{
			"namespace":      spec.namespace,
			"serviceaccount": map[string]string{"name": spec.serviceAccount, "uid": "uid-1"},
		}
	}
	token := jwt.NewWithClaims(s.method(), claims)
	token.Header["kid"] = s.keyID
	if spec.keyID != nil {
		token.Header["kid"] = *spec.keyID
	}
	signed, err := token.SignedString(s.key)
	require.NoError(t, err)
	return signed
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// fakeCluster is an in-process API server that serves the OIDC discovery
// document and the JWKS, like the Kubernetes one.
type fakeCluster struct {
	*httptest.Server

	mu            sync.Mutex
	keys          []map[string]string
	issuer        string
	failing       bool
	failKeys      bool   // the key set endpoint fails while discovery works
	jwksURI       string // the jwks_uri the discovery document names
	discoveries   int
	keyFetches    int
	authorization []string
}

func newFakeCluster(t *testing.T, signers ...signer) *fakeCluster {
	t.Helper()
	// The document names a public host: the core must use only its path.
	cluster := &fakeCluster{issuer: testIssuer, jwksURI: "https://public.example.invalid/openid/v1/jwks"}
	cluster.setKeys(signers...)
	cluster.Server = httptest.NewServer(http.HandlerFunc(cluster.serve))
	t.Cleanup(cluster.Close)
	return cluster
}

func (c *fakeCluster) setKeys(signers ...signer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = nil
	for _, s := range signers {
		c.keys = append(c.keys, s.jwk())
	}
}

func (c *fakeCluster) setFailing(failing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failing = failing
}

func (c *fakeCluster) setJWKSURI(uri string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jwksURI = uri
}

func (c *fakeCluster) setKeysFailing(failing bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failKeys = failing
}

func (c *fakeCluster) setIssuer(issuer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.issuer = issuer
}

func (c *fakeCluster) fetchCounts() (discoveries, keyFetches int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.discoveries, c.keyFetches
}

func (c *fakeCluster) authorizations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.authorization...)
}

func (c *fakeCluster) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authorization = append(c.authorization, r.Header.Get("Authorization"))
	if c.failing {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		c.discoveries++
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": c.issuer, "jwks_uri": c.jwksURI})
	case "/openid/v1/jwks":
		c.keyFetches++
		if c.failKeys {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": c.keys})
	default:
		http.NotFound(w, r)
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}
