package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/url"
	"strings"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// The console session on /v1 (docs/API.md section 1, ADR-007 addendum): the
// organization console calls the same REST API as an integration, with its
// session cookie instead of an API key. The rules, all fail-closed:
//
//   - Only on the console host (ConsoleOrigin). On any other host the cookie
//     is ignored and the request needs an API key.
//   - Only without an Authorization header. With one, the API-key path runs
//     unchanged: the two are never mixed.
//   - Every unsafe request needs an Origin equal to ConsoleOrigin and the
//     X-CSRF-Token bound to the session (the console's own check).
//   - The adapter decides nothing about tenancy or permission: it forwards
//     the session (and the organization the console names) to the Mail Core,
//     which resolves the member's role to its scopes, takes the organization
//     from the membership, rejects expired or revoked sessions, audits the
//     member and enforces each route's scope like for a key.

// OrgHeader is the request header that names which of the signed-in user's
// organizations a /v1 call is for. The core checks it against the user's
// memberships; it may be omitted by a user with exactly one.
const OrgHeader = authn.OrgHeader

// maxOrgHeaderLength bounds the organization ID forwarded to the core.
const maxOrgHeaderLength = 64

// sessionCredential is a console session the adapter accepted for a /v1 call.
type sessionCredential struct {
	token string
	org   string
}

type sessionCredentialKey struct{}

func sessionCredentialFrom(ctx context.Context) (sessionCredential, bool) {
	cred, ok := ctx.Value(sessionCredentialKey{}).(sessionCredential)
	return cred, ok
}

// withSessionAuth accepts the console session on the REST API routes. It
// does nothing when the console is off (consoleOrigin empty).
func withSessionAuth(consoleOrigin string, next http.Handler) http.Handler {
	if consoleOrigin == "" {
		return next
	}
	consoleHost := hostOfOrigin(consoleOrigin)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsSession(r, consoleHost) {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie(SessionCookie)
		if err != nil || cookie.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		if isUnsafeMethod(r.Method) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Origin")), []byte(consoleOrigin)) != 1 {
				writeProblem(w, r, 0, reason.UnauthorizedScope, "Cross-site request refused.", "", 0)
				return
			}
			if !validCSRF(cookie.Value, r.Header.Get(CSRFHeader)) {
				writeProblem(w, r, 0, reason.UnauthorizedScope, "Missing or invalid "+CSRFHeader+".", "", 0)
				return
			}
		}
		org := r.Header.Get(OrgHeader)
		if len(org) > maxOrgHeaderLength {
			invalid(w, r, OrgHeader, "The organization is not valid.")
			return
		}
		ctx := context.WithValue(r.Context(), sessionCredentialKey{}, sessionCredential{token: cookie.Value, org: org})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// acceptsSession reports whether a request is of the kind that may use the
// session: a REST API route (not the tools mount), on the console host,
// without an Authorization header.
func acceptsSession(r *http.Request, consoleHost string) bool {
	if len(r.Header.Values(authn.AuthorizationHeader)) > 0 {
		return false
	}
	path := r.URL.Path
	if !strings.HasPrefix(path, "/v1/") || path == ToolsPrefix || strings.HasPrefix(path, ToolsPrefix+"/") {
		return false
	}
	return strings.EqualFold(r.Host, consoleHost)
}

func isUnsafeMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// hostOfOrigin returns the host (with any port) of a validated origin.
func hostOfOrigin(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Host
}

// sessionBucketKey is the per-credential rate-limit key of a session: a short
// hash of the token, never the token itself.
func sessionBucketKey(cred sessionCredential) string {
	sum := sha256.Sum256([]byte(cred.token))
	return "session:" + hex.EncodeToString(sum[:8])
}

// coreCredentialHeaders sets on a core request the credential of the
// caller: the console session through the console service token, or the
// caller's own Authorization header (an API key or OAuth token).
func coreCredentialHeaders(h http.Header, r *http.Request, consoleToken string) {
	cred, ok := sessionCredentialFrom(r.Context())
	if !ok {
		h.Set(authn.AuthorizationHeader, r.Header.Get(authn.AuthorizationHeader))
		return
	}
	h.Set(authn.AuthorizationHeader, "Bearer "+consoleToken)
	h.Set(authn.SessionHeader, cred.token)
	h.Set(OrgHeader, cred.org)
}
