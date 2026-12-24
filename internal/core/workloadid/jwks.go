package workloadid

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// DefaultMinRefreshInterval bounds how often the cluster is asked for its
	// signing keys, so tokens with unknown key IDs cannot make the core hammer
	// the API server.
	DefaultMinRefreshInterval = 30 * time.Second
	// maxDocumentBytes bounds the discovery document and the key set.
	maxDocumentBytes = 1 << 20
	// minRSAKeyBits is the smallest RSA key accepted from the key set.
	minRSAKeyBits = 2048
	// discoveryPath is the OpenID Connect discovery document of the API server.
	discoveryPath = "/.well-known/openid-configuration"
)

// RemoteKeysConfig configures RemoteKeys.
type RemoteKeysConfig struct {
	// APIURL is the Kubernetes API server (https://kubernetes.default.svc).
	APIURL string
	// Issuer is the issuer the discovery document must announce.
	Issuer string
	// TokenFile is the core's own service account token, sent to the API
	// server. Empty sends no credentials (a test server).
	TokenFile string
	// HTTPClient reaches the API server; it must trust the cluster CA
	// (NewHTTPClient).
	HTTPClient *http.Client
	// MinRefreshInterval is the least time between two fetches, failed ones
	// included; DefaultMinRefreshInterval when zero.
	MinRefreshInterval time.Duration
	// Now returns the current time; time.Now when nil.
	Now func() time.Time
}

// RemoteKeys is a KeySource backed by the cluster's OIDC discovery: it reads
// the API server's discovery document, follows its jwks_uri and caches the
// keys by key ID. An unknown key ID triggers a refresh (the cluster rotated
// its signing key), at most once per MinRefreshInterval.
type RemoteKeys struct {
	cfg RemoteKeysConfig
	api *url.URL

	// cacheMu guards keys, so verifications of cached keys never wait for a
	// fetch. refreshes runs one refresh at a time and shares its outcome with
	// every lookup that missed the cache meanwhile; fetchedAt and fetched are
	// only touched inside it.
	cacheMu   sync.RWMutex
	keys      map[string]crypto.PublicKey
	refreshes singleflight.Group
	fetchedAt time.Time
	fetched   bool
}

// NewRemoteKeys returns a key source for cfg. It does not contact the API
// server: the first token triggers the first fetch.
func NewRemoteKeys(cfg RemoteKeysConfig) (*RemoteKeys, error) {
	api, err := url.Parse(cfg.APIURL)
	if err != nil || api.Host == "" || (api.Scheme != "https" && api.Scheme != "http") {
		return nil, errors.New("workloadid: APIURL must be an absolute http(s) URL")
	}
	if cfg.Issuer == "" || cfg.HTTPClient == nil {
		return nil, errors.New("workloadid: an issuer and an HTTP client are required")
	}
	if cfg.MinRefreshInterval == 0 {
		cfg.MinRefreshInterval = DefaultMinRefreshInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &RemoteKeys{cfg: cfg, api: api}, nil
}

// Key implements KeySource.
func (r *RemoteKeys) Key(ctx context.Context, keyID string) (crypto.PublicKey, error) {
	if key, ok := r.cached(keyID); ok {
		return key, nil
	}
	// One refresh at a time: lookups that miss while it runs wait for it and
	// then read the cache, so a burst of tokens signed by a new key costs one
	// fetch.
	_, err, _ := r.refreshes.Do("keys", func() (any, error) { return nil, r.refresh(ctx) })
	if key, ok := r.cached(keyID); ok {
		return key, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workloadid: %w", err)
	}
	return nil, ErrUnknownKey
}

// refresh fetches the key set unless the last fetch is more recent than
// MinRefreshInterval, and replaces the cache with it.
func (r *RemoteKeys) refresh(ctx context.Context) error {
	if r.fetched && r.cfg.Now().Sub(r.fetchedAt) < r.cfg.MinRefreshInterval {
		return nil
	}
	keys, err := r.fetch(ctx)
	r.fetched, r.fetchedAt = true, r.cfg.Now()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}
	r.cacheMu.Lock()
	r.keys = keys
	r.cacheMu.Unlock()
	return nil
}

func (r *RemoteKeys) cached(keyID string) (crypto.PublicKey, bool) {
	r.cacheMu.RLock()
	defer r.cacheMu.RUnlock()
	key, ok := r.keys[keyID]
	return key, ok
}

// fetch reads the discovery document and the key set it points to.
func (r *RemoteKeys) fetch(ctx context.Context) (map[string]crypto.PublicKey, error) {
	var discovery struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := r.getJSON(ctx, r.api.JoinPath(discoveryPath), &discovery); err != nil {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	if discovery.Issuer != r.cfg.Issuer {
		return nil, errors.New("discovery: the API server announces another issuer than the configured one")
	}
	// Only the path of jwks_uri is used, resolved against the API server: the
	// core's token is never sent to a host the document names.
	jwksURI, err := url.Parse(discovery.JWKSURI)
	if err != nil || jwksURI.Path == "" {
		return nil, errors.New("discovery: jwks_uri is not a URL")
	}
	target := *r.api
	target.Path, target.RawQuery = jwksURI.Path, jwksURI.RawQuery
	var set json.RawMessage
	if err := r.getJSON(ctx, &target, &set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	return ParseKeySet(set)
}

// ParseKeySet returns the usable signing keys of a JWK set (RFC 7517) by
// key ID; encryption keys, unsupported types and weak or malformed keys are
// skipped, and a set without any usable key is an error. It also serves the
// OpenID Connect provider driver (internal/core/oidc).
func ParseKeySet(document []byte) (map[string]crypto.PublicKey, error) {
	var set struct {
		Keys []jsonWebKey `json:"keys"`
	}
	if err := json.Unmarshal(document, &set); err != nil {
		return nil, fmt.Errorf("jwks: decoding: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	for i := range set.Keys {
		if key, ok := set.Keys[i].publicKey(); ok {
			keys[set.Keys[i].KeyID] = key
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("jwks: no usable signing key")
	}
	return keys, nil
}

func (r *RemoteKeys) getJSON(ctx context.Context, target *url.URL, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return fmt.Errorf("building the request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	if r.cfg.TokenFile != "" {
		token, err := os.ReadFile(r.cfg.TokenFile)
		if err != nil {
			return fmt.Errorf("reading the service account token: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	response, err := r.cfg.HTTPClient.Do(request)
	if err != nil {
		return fmt.Errorf("request: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("the API server answered %d", response.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxDocumentBytes)).Decode(out); err != nil {
		return fmt.Errorf("decoding: %w", err)
	}
	return nil
}

// NewHTTPClient returns a client for the API server that trusts the CA bundle
// in caFile (the cluster CA; the system roots when empty).
func NewHTTPClient(caFile string, timeout time.Duration) (*http.Client, error) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the path is operator configuration (CONCORD_WORKLOAD_API_CA_FILE)
		if err != nil {
			return nil, fmt.Errorf("workloadid: reading the cluster CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("workloadid: the cluster CA file holds no certificate")
		}
		tlsConfig.RootCAs = pool
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     tlsConfig,
		TLSHandshakeTimeout: timeout,
		ForceAttemptHTTP2:   true,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        4,
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

// jsonWebKey is the part of a JWK (RFC 7517) the core reads.
type jsonWebKey struct {
	KeyType string `json:"kty"`
	KeyID   string `json:"kid"`
	Use     string `json:"use"`
	N       string `json:"n"`
	E       string `json:"e"`
	Curve   string `json:"crv"`
	X       string `json:"x"`
	Y       string `json:"y"`
}

// publicKey returns the key of a signing JWK with a key ID; ok is false for
// anything else (an encryption key, an unsupported type, a weak or malformed
// key), which is skipped.
func (k jsonWebKey) publicKey() (crypto.PublicKey, bool) {
	if k.KeyID == "" || (k.Use != "" && k.Use != "sig") {
		return nil, false
	}
	switch k.KeyType {
	case "RSA":
		return k.rsaKey()
	case "EC":
		return k.ecKey()
	default:
		return nil, false
	}
}

func (k jsonWebKey) rsaKey() (crypto.PublicKey, bool) {
	modulus, okN := decodeBigInt(k.N)
	exponent, okE := decodeBigInt(k.E)
	if !okN || !okE || modulus.BitLen() < minRSAKeyBits || !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() >= 1<<31 {
		return nil, false
	}
	return &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}, true
}

func (k jsonWebKey) ecKey() (crypto.PublicKey, bool) {
	var curve elliptic.Curve
	switch k.Curve {
	case "P-256":
		curve = elliptic.P256()
	case "P-384":
		curve = elliptic.P384()
	default:
		return nil, false
	}
	x, okX := decodeBigInt(k.X)
	y, okY := decodeBigInt(k.Y)
	size := (curve.Params().BitSize + 7) / 8
	if !okX || !okY || x.BitLen() > size*8 || y.BitLen() > size*8 {
		return nil, false
	}
	point := make([]byte, 1+2*size)
	point[0] = 4
	x.FillBytes(point[1 : 1+size])
	y.FillBytes(point[1+size:])
	key, err := ecdsa.ParseUncompressedPublicKey(curve, point)
	if err != nil {
		return nil, false
	}
	return key, true
}

func decodeBigInt(encoded string) (*big.Int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	return new(big.Int).SetBytes(raw), true
}
