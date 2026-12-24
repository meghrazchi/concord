// Package oidctest is an OpenID Connect provider for tests: discovery, JWKS
// and a token endpoint that checks the client secret and PKCE and signs ID
// tokens with a throwaway key.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const keyID = "test-key"

// ClientID and ClientSecret are the registration the provider accepts.
const (
	ClientID     = "concord-console"
	ClientSecret = "test-client-secret"
)

type grant struct {
	challenge string
	claims    jwt.MapClaims
}

// Provider is the running test provider. It is safe for concurrent use.
type Provider struct {
	// Issuer is the provider's issuer URL (http on loopback).
	Issuer string

	key *ecdsa.PrivateKey
	mu  sync.Mutex
	n   int
	// grants are the codes waiting to be exchanged.
	grants map[string]grant
}

// New starts a provider that stops with the test.
func New(tb testing.TB) *Provider {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatalf("oidctest: key: %v", err)
	}
	p := &Provider{key: key, grants: map[string]grant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.discovery)
	mux.HandleFunc("GET /jwks", p.jwks)
	mux.HandleFunc("POST /token", p.token)
	server := httptest.NewServer(mux)
	tb.Cleanup(server.Close)
	p.Issuer = server.URL
	return p
}

// Authorize plays the user signing in at the authorization URL and returns
// the code and state the provider would send back. claims are merged over
// the standard ones (email, email_verified, amr, ...); a nil value removes
// a claim.
func (p *Provider) Authorize(tb testing.TB, authorizationURL string, claims map[string]any) (code, state string) {
	tb.Helper()
	u, err := url.Parse(authorizationURL)
	if err != nil {
		tb.Fatalf("oidctest: authorization URL: %v", err)
	}
	query := u.Query()
	now := time.Now()
	token := jwt.MapClaims{
		"iss": p.Issuer, "aud": query.Get("client_id"), "sub": "subject-1", "nonce": query.Get("nonce"),
		"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "email_verified": true,
	}
	for name, value := range claims {
		if value == nil {
			delete(token, name)
			continue
		}
		token[name] = value
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	code = "code-" + strconv.Itoa(p.n)
	p.grants[code] = grant{challenge: query.Get("code_challenge"), claims: token}
	return code, query.Get("state")
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value) //nolint:errcheck,gosec // a test server
}

func (p *Provider) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": p.Issuer, "authorization_endpoint": p.Issuer + "/authorize",
		"token_endpoint": p.Issuer + "/token", "jwks_uri": p.Issuer + "/jwks",
	})
}

func (p *Provider) jwks(w http.ResponseWriter, _ *http.Request) {
	point, err := p.key.PublicKey.Bytes()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	encode := base64.RawURLEncoding.EncodeToString
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "kid": keyID, "use": "sig", "x": encode(point[1:33]), "y": encode(point[33:]),
	}}})
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	id, secret, ok := r.BasicAuth()
	if !ok || id != ClientID || secret != ClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	p.mu.Lock()
	pending, known := p.grants[r.PostFormValue("code")]
	delete(p.grants, r.PostFormValue("code"))
	p.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if !known || base64.RawURLEncoding.EncodeToString(sum[:]) != pending.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, pending.claims)
	token.Header["kid"] = keyID
	signed, err := token.SignedString(p.key)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id_token": signed, "token_type": "Bearer"})
}
