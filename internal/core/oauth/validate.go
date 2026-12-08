package oauth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Limits of client metadata and request parameters.
const (
	// MaxRedirectURIs bounds the redirect URIs of one client.
	MaxRedirectURIs = 10
	// MaxURILen bounds a redirect URI or resource in bytes.
	MaxURILen = 2000
	// MaxClientNameLen bounds a client name in characters.
	MaxClientNameLen = 100
	// MaxScopeLen bounds the scope parameter in bytes.
	MaxScopeLen = 1024
	// DefaultClientName names a client that registered without a name.
	DefaultClientName = "Unnamed client"

	challengeLen   = 43 // BASE64URL(SHA-256): 32 bytes, unpadded
	minVerifierLen = 43
	maxVerifierLen = 128
)

// visibleASCII reports whether s holds only printable ASCII without spaces
// (what a URI may contain once percent-encoded).
func visibleASCII(s string) bool {
	for i := range len(s) {
		if c := s[i]; c <= ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}

// hostChars reports whether a URI authority's host and port use only the
// characters of DNS names, IPv4 and bracketed IPv6 literals (url.Parse
// decodes percent-escapes in hosts; those are refused).
func hostChars(h string) bool {
	for i := range len(h) {
		c := h[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '-' && c != ':' && c != '[' && c != ']' {
			return false
		}
	}
	return true
}

// isLoopback reports whether host (without port or brackets) is a loopback
// host a native client may listen on (RFC 8252 §7.3; "localhost" is
// accepted too because common MCP clients register it).
func isLoopback(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// ValidateRedirectURI checks one redirect URI of a registration: an
// absolute https URI, or an http URI on a loopback host (any port, RFC
// 8252), without user info, fragment or wildcard, at most MaxURILen bytes of
// visible ASCII. The URI is stored and compared as given.
func ValidateRedirectURI(raw string) error {
	if raw == "" || len(raw) > MaxURILen || !visibleASCII(raw) {
		return invalidRedirect("must be 1-2000 visible ASCII characters")
	}
	if strings.ContainsAny(raw, "#*") {
		return invalidRedirect("must not contain a fragment or a wildcard")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return invalidRedirect("must be an absolute URI with a host and no user info")
	}
	host := u.Hostname()
	if host == "" || !hostChars(u.Host) {
		return invalidRedirect("must name a host")
	}
	switch {
	case strings.HasPrefix(raw, "https://"):
		return nil
	case strings.HasPrefix(raw, "http://"):
		if !isLoopback(host) {
			return invalidRedirect("http is allowed only on a loopback address (127.0.0.1, [::1] or localhost)")
		}
		return nil
	default:
		return invalidRedirect("must use https, or http on a loopback address")
	}
}

// MatchRedirectURI returns requested when it is one of the registered
// redirect URIs: byte for byte, or, for an http loopback URI, with the same
// host, path and query on any port (RFC 8252 §7.3, a native client picks
// its port when it starts).
func MatchRedirectURI(registered []string, requested string) (string, bool) {
	if requested == "" {
		return "", false
	}
	for _, r := range registered {
		if subtle.ConstantTimeCompare([]byte(r), []byte(requested)) == 1 {
			return requested, true
		}
	}
	if ValidateRedirectURI(requested) != nil {
		return "", false
	}
	req, ok := loopbackWithoutPort(requested)
	if !ok {
		return "", false
	}
	for _, r := range registered {
		if reg, ok := loopbackWithoutPort(r); ok && subtle.ConstantTimeCompare([]byte(reg), []byte(req)) == 1 {
			return requested, true
		}
	}
	return "", false
}

// loopbackWithoutPort returns raw without its port when raw is literally
// "http://" followed by a loopback host; everything else must then match
// byte for byte.
func loopbackWithoutPort(raw string) (string, bool) {
	const prefix = "http://"
	if !strings.HasPrefix(raw, prefix) {
		return "", false
	}
	rest := raw[len(prefix):]
	end := strings.IndexAny(rest, "/?")
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	host := authority
	if i := strings.LastIndexByte(authority, ':'); i >= 0 && !strings.HasSuffix(authority, "]") {
		host = authority[:i]
		for _, c := range authority[i+1:] {
			if c < '0' || c > '9' {
				return "", false
			}
		}
	}
	if !isLoopback(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")) {
		return "", false
	}
	return prefix + host + tail, true
}

// CanonicalResource returns the canonical form of an RFC 8707 resource
// indicator: an absolute http(s) URI with a lower-case scheme and host, no
// user info, query or fragment, and no trailing slash ("https://mcp.example
// /mcp/" and "HTTPS://MCP.example/mcp" are the same resource).
func CanonicalResource(raw string) (string, bool) {
	if raw == "" || len(raw) > MaxURILen || !visibleASCII(raw) || strings.ContainsAny(raw, "#?*") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" || u.Hostname() == "" || !hostChars(u.Host) {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", false
	}
	// Escaping can lengthen the path, so the bound is checked again on the
	// result: a canonical form is always a valid input (idempotence).
	canonical := scheme + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
	if len(canonical) > MaxURILen {
		return "", false
	}
	return canonical, true
}

// ValidChallenge reports whether s is a PKCE S256 code challenge: 43
// characters of unpadded base64url.
func ValidChallenge(s string) bool {
	if len(s) != challengeLen {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && len(raw) == sha256.Size
}

// validVerifier reports whether v is an RFC 7636 code verifier: 43 to 128
// characters of [A-Za-z0-9-._~].
func validVerifier(v string) bool {
	if len(v) < minVerifierLen || len(v) > maxVerifierLen {
		return false
	}
	for i := range len(v) {
		c := v[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' && c != '_' && c != '~' {
			return false
		}
	}
	return true
}

// VerifyPKCE reports whether verifier proves challenge with S256, comparing
// in constant time.
func VerifyPKCE(verifier, challenge string) bool {
	if !validVerifier(verifier) || !ValidChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// ParseScope parses a space-separated scope parameter into OAuth-grantable
// scopes, de-duplicated in order. An empty parameter is every grantable
// scope (the user picks at consent). Unknown and non-grantable scopes are
// invalid_scope.
func ParseScope(raw string) ([]model.Scope, error) {
	if len(raw) > MaxScopeLen || !utf8.ValidString(raw) {
		return nil, oauthError(ErrInvalidScope, "the scope parameter is too long", true)
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return model.OAuthScopes(), nil
	}
	out := make([]model.Scope, 0, len(fields))
	for _, f := range fields {
		s := model.Scope(f)
		if !s.Valid() || !s.OAuthGrantable() {
			return nil, oauthError(ErrInvalidScope, "scope "+quote(f)+" cannot be granted to an OAuth client", true)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// FormatScope joins scopes with spaces.
func FormatScope(scopes []model.Scope) string {
	parts := make([]string, len(scopes))
	for i, s := range scopes {
		parts[i] = string(s)
	}
	return strings.Join(parts, " ")
}

func quote(s string) string {
	const maxLen = 40
	if len(s) > maxLen {
		s = s[:maxLen] + "..."
	}
	return `"` + strings.ToValidUTF8(s, "") + `"`
}

// Registration is the client metadata of an RFC 7591 registration request
// that the server understands; other metadata is ignored (RFC 7591 §2).
type Registration struct {
	// ClientName is shown to users at consent (untrusted).
	ClientName string
	// RedirectURIs are the exact redirect URIs.
	RedirectURIs []string
	// GrantTypes must be a subset of authorization_code and refresh_token.
	GrantTypes []string
	// ResponseTypes must be empty or ["code"].
	ResponseTypes []string
	// TokenEndpointAuthMethod must be empty or "none" (public clients).
	TokenEndpointAuthMethod string
}

// validName checks a client name: printable characters only, so the
// consent screen cannot be spoofed with control, bidirectional-override or
// zero-width characters.
func validName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return DefaultClientName, nil
	}
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > MaxClientNameLen {
		return "", oauthError(ErrInvalidClientMetadata, "client_name must be at most 100 characters", false)
	}
	for _, r := range name {
		if r != ' ' && (!unicode.IsGraphic(r) || unicode.Is(unicode.Bidi_Control, r) || unicode.In(r, unicode.Cf)) {
			return "", oauthError(ErrInvalidClientMetadata, "client_name must contain printable characters only", false)
		}
	}
	return name, nil
}

// validFlows checks registered grant and response types: the
// authorization code flow, optionally with refresh tokens.
func validFlows(grantTypes, responseTypes []string) error {
	hasCode := len(grantTypes) == 0
	for _, g := range grantTypes {
		switch g {
		case GrantAuthorizationCode:
			hasCode = true
		case GrantRefreshToken:
		default:
			return oauthError(ErrInvalidClientMetadata, "grant_types may contain authorization_code and refresh_token only", false)
		}
	}
	if !hasCode {
		return oauthError(ErrInvalidClientMetadata, "grant_types must include authorization_code", false)
	}
	for _, r := range responseTypes {
		if r != "code" {
			return oauthError(ErrInvalidClientMetadata, "response_types may contain code only", false)
		}
	}
	return nil
}

// ValidateRegistration checks in and returns the client name and redirect
// URIs to store (de-duplicated, in order).
func ValidateRegistration(in Registration) (string, []string, error) {
	switch in.TokenEndpointAuthMethod {
	case "", "none":
	default:
		return "", nil, oauthError(ErrInvalidClientMetadata, "only public clients are supported: token_endpoint_auth_method must be none", false)
	}
	if err := validFlows(in.GrantTypes, in.ResponseTypes); err != nil {
		return "", nil, err
	}
	name, err := validName(in.ClientName)
	if err != nil {
		return "", nil, err
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > MaxRedirectURIs {
		return "", nil, oauthError(ErrInvalidRedirectURI, "between 1 and 10 redirect_uris are required", false)
	}
	uris := make([]string, 0, len(in.RedirectURIs))
	for _, u := range in.RedirectURIs {
		if err := ValidateRedirectURI(u); err != nil {
			return "", nil, err
		}
		if !slices.Contains(uris, u) {
			uris = append(uris, u)
		}
	}
	return name, uris, nil
}
