package authn

import (
	"errors"
	"net/http"
	"strings"
)

// ErrNoCredentials is returned when the Authorization header is absent.
var ErrNoCredentials = errors.New("authn: no credentials")

// ErrMalformedAuthorization is returned when the Authorization header is not
// exactly one "Bearer <token>" value.
var ErrMalformedAuthorization = errors.New("authn: malformed authorization header")

// AuthorizationHeader is the header adapters forward to the Mail Core.
const AuthorizationHeader = "Authorization"

// ResourceHeader carries, from an adapter that serves an OAuth protected
// resource (concord-mcp), the canonical URI of that resource. The Mail Core
// accepts an OAuth access token only when it was issued for this resource
// (RFC 8707 audience binding); adapters that are not protected resources
// never set it, so OAuth tokens presented to them are refused.
const ResourceHeader = "X-Concord-Resource"

// BearerToken extracts the token from a single "Authorization: Bearer <token>"
// header. The scheme is case-insensitive (RFC 9110 §11.1); exactly one space
// separates scheme and token; the token must be non-empty and contain no
// whitespace or control characters. Multiple Authorization headers are
// rejected.
func BearerToken(h http.Header) (string, error) {
	values := h.Values(AuthorizationHeader)
	switch len(values) {
	case 0:
		return "", ErrNoCredentials
	case 1:
	default:
		return "", ErrMalformedAuthorization
	}
	v := values[0]
	const scheme = "bearer "
	if len(v) <= len(scheme) || !strings.EqualFold(v[:len(scheme)], scheme) {
		return "", ErrMalformedAuthorization
	}
	token := v[len(scheme):]
	for i := range len(token) {
		if c := token[i]; c <= ' ' || c == 0x7f {
			return "", ErrMalformedAuthorization
		}
	}
	return token, nil
}

// SetBearerToken sets the Authorization header to "Bearer <token>".
func SetBearerToken(h http.Header, token string) {
	h.Set(AuthorizationHeader, "Bearer "+token)
}
