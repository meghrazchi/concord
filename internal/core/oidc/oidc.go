// Package oidc is the driver of ports.OIDCProvider: OpenID Connect
// discovery, the authorization code exchange with PKCE and the verification
// of the ID token (OpenID Connect Core 1.0 section 3.1).
//
// The issuer URL is chosen by a customer, so every connection goes through
// the SSRF guard (netguard), redirects are not followed, answers are bounded
// and no error names a host or echoes what the provider sent.
package oidc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/workloadid"
	"github.com/meghrazchi/concord/internal/platform/netguard"
)

const (
	discoveryPath = "/.well-known/openid-configuration"
	// maxDocumentBytes bounds every answer of a provider.
	maxDocumentBytes = 256 << 10
	// leeway is the clock skew tolerated on exp, nbf and iat.
	leeway = time.Minute
	// maxTokenAge refuses an ID token issued long before the exchange.
	maxTokenAge = 15 * time.Minute
)

// signingMethods are the asymmetric algorithms accepted; "none" and HMAC
// are refused.
var signingMethods = []string{"RS256", "RS384", "RS512", "ES256", "ES384"}

// Config configures the driver.
type Config struct {
	// AllowInsecure accepts http issuers and loopback and private addresses
	// (development only).
	AllowInsecure bool
	// Timeout bounds one request (default 10s).
	Timeout time.Duration
	// RootCAs overrides the system roots (tests).
	RootCAs *x509.CertPool
	// Now reads the time; time.Now when nil.
	Now func() time.Time
}

// Provider implements ports.OIDCProvider.
type Provider struct {
	client        *http.Client
	allowInsecure bool
	now           func() time.Time
}

var _ ports.OIDCProvider = (*Provider)(nil)

// New returns the driver.
func New(cfg Config) *Provider {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	policy := netguard.Policy{AllowPrivate: cfg.AllowInsecure}
	dialer := &net.Dialer{Timeout: cfg.Timeout, Control: policy.Control}
	return &Provider{
		client: &http.Client{
			Transport: &http.Transport{
				DialContext:            dialer.DialContext,
				TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: cfg.RootCAs},
				ForceAttemptHTTP2:      true,
				TLSHandshakeTimeout:    cfg.Timeout,
				MaxResponseHeaderBytes: 16 << 10,
				IdleConnTimeout:        90 * time.Second,
				MaxIdleConns:           16,
			},
			Timeout:       cfg.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		allowInsecure: cfg.AllowInsecure,
		now:           cfg.Now,
	}
}

func unavailable(what string) error { return fmt.Errorf("oidc: %s: %w", what, model.ErrUnavailable) }

func refused(what string) error { return fmt.Errorf("oidc: %s: %w", what, model.ErrUnauthenticated) }

type discovery struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

func (p *Provider) allowedURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && u.User == nil && u.Fragment == "" &&
		(u.Scheme == "https" || (u.Scheme == "http" && p.allowInsecure))
}

// do sends a request and returns the status and the bounded body.
func (p *Provider) do(req *http.Request) (status int, body []byte, err error) {
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		// The error names the host; only the fact is kept.
		return 0, nil, unavailable("the provider cannot be reached")
	}
	defer func() { _ = resp.Body.Close() }() //nolint:gosec // close error is not actionable
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxDocumentBytes))
	if err != nil {
		return 0, nil, unavailable("reading the answer")
	}
	return resp.StatusCode, body, nil
}

func (p *Provider) get(ctx context.Context, target string) ([]byte, error) {
	if !p.allowedURL(target) {
		return nil, unavailable("the provider names a URL that is not allowed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, http.NoBody)
	if err != nil {
		return nil, unavailable("building the request")
	}
	status, body, err := p.do(req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, unavailable("the provider refused the request")
	}
	return body, nil
}

func (p *Provider) discover(ctx context.Context, issuer string) (discovery, error) {
	var doc discovery
	body, err := p.get(ctx, strings.TrimSuffix(issuer, "/")+discoveryPath)
	if err != nil {
		return doc, err
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return doc, unavailable("the discovery document is not JSON")
	}
	// OpenID Connect Discovery 4.3: the issuer must be identical.
	if doc.Issuer != issuer {
		return doc, unavailable("the discovery document names another issuer")
	}
	if !p.allowedURL(doc.AuthorizationEndpoint) || !p.allowedURL(doc.TokenEndpoint) || !p.allowedURL(doc.JWKSURI) {
		return doc, unavailable("the discovery document is incomplete")
	}
	return doc, nil
}

// AuthorizationURL implements ports.OIDCProvider.
func (p *Provider) AuthorizationURL(ctx context.Context, client ports.OIDCClient, request ports.OIDCAuthRequest) (string, error) {
	doc, err := p.discover(ctx, client.Issuer)
	if err != nil {
		return "", err
	}
	target, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", unavailable("the authorization endpoint is not a URL")
	}
	query := target.Query()
	for key, value := range map[string]string{
		"response_type": "code", "scope": "openid email", "client_id": client.ClientID, "redirect_uri": client.RedirectURL,
		"state": request.State, "nonce": request.Nonce, "code_challenge": request.CodeChallenge, "code_challenge_method": "S256",
	} {
		query.Set(key, value)
	}
	target.RawQuery = query.Encode()
	return target.String(), nil
}

// idToken asks the token endpoint for the ID token of code.
func (p *Provider) idToken(ctx context.Context, doc discovery, client ports.OIDCClient, code, codeVerifier string) (string, error) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {client.RedirectURL},
		"code_verifier": {codeVerifier}, "client_id": {client.ClientID},
	}
	// client_secret_basic is the default when the provider lists nothing.
	basic := len(doc.TokenAuthMethods) == 0 || slices.Contains(doc.TokenAuthMethods, "client_secret_basic")
	if !basic {
		form.Set("client_secret", client.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", unavailable("building the request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basic {
		req.SetBasicAuth(url.QueryEscape(client.ClientID), url.QueryEscape(client.ClientSecret))
	}
	status, body, err := p.do(req)
	if err != nil {
		return "", err
	}
	switch {
	case status >= http.StatusInternalServerError:
		return "", unavailable("the token endpoint failed")
	case status != http.StatusOK:
		return "", refused("the provider refused the code")
	}
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.IDToken == "" {
		return "", refused("the token answer holds no ID token")
	}
	return answer.IDToken, nil
}

// flexibleBool reads email_verified, which some providers send as a string.
type flexibleBool struct {
	present, value bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (b *flexibleBool) UnmarshalJSON(data []byte) error {
	b.present = true
	b.value = strings.Trim(string(data), `"`) == "true"
	return nil
}

type idClaims struct {
	Nonce           string       `json:"nonce"`
	Email           string       `json:"email"`
	EmailVerified   flexibleBool `json:"email_verified"`
	AuthorizedParty string       `json:"azp"`
	Methods         []string     `json:"amr"`
	jwt.RegisteredClaims
}

// Exchange implements ports.OIDCProvider.
func (p *Provider) Exchange(ctx context.Context, client ports.OIDCClient, code, codeVerifier string) (ports.OIDCClaims, error) {
	var none ports.OIDCClaims
	if code == "" || len(code) > 4096 {
		return none, refused("the code is missing or too long")
	}
	doc, err := p.discover(ctx, client.Issuer)
	if err != nil {
		return none, err
	}
	raw, err := p.idToken(ctx, doc, client, code, codeVerifier)
	if err != nil {
		return none, err
	}
	body, err := p.get(ctx, doc.JWKSURI)
	if err != nil {
		return none, err
	}
	keys, err := workloadid.ParseKeySet(body)
	if err != nil {
		return none, unavailable("the provider publishes no usable signing key")
	}
	return p.verify(client, raw, func(token *jwt.Token) (any, error) {
		keyID, ok := token.Header["kid"].(string)
		if !ok && len(keys) == 1 {
			for _, only := range keys {
				return only, nil
			}
		}
		key, known := keys[keyID]
		if !known {
			return nil, refused("unknown signing key")
		}
		return key, nil
	})
}

// verify checks signature, issuer, audience and lifetime of the ID token.
func (p *Provider) verify(client ports.OIDCClient, raw string, keys jwt.Keyfunc) (ports.OIDCClaims, error) {
	var claims idClaims
	parser := jwt.NewParser(
		jwt.WithValidMethods(signingMethods), jwt.WithIssuer(client.Issuer), jwt.WithAudience(client.ClientID),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(leeway), jwt.WithTimeFunc(p.now),
	)
	if _, err := parser.ParseWithClaims(raw, &claims, keys); err != nil {
		return ports.OIDCClaims{}, refused("the ID token does not verify")
	}
	switch {
	case claims.Subject == "" || claims.IssuedAt == nil || p.now().Sub(claims.IssuedAt.Time) > maxTokenAge:
		return ports.OIDCClaims{}, refused("the ID token has no subject or is old")
	case (len(claims.Audience) > 1 || claims.AuthorizedParty != "") && claims.AuthorizedParty != client.ClientID:
		return ports.OIDCClaims{}, refused("the ID token was issued to another party")
	}
	return ports.OIDCClaims{
		Subject: claims.Subject, Email: claims.Email, Nonce: claims.Nonce,
		EmailUnverified: claims.EmailVerified.present && !claims.EmailVerified.value,
		MultiFactor:     slices.Contains(claims.Methods, "mfa"),
	}, nil
}
