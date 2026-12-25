package ports

import "context"

// OIDCClient names one registration at an OpenID Connect provider.
type OIDCClient struct {
	// Issuer is the provider's issuer URL.
	Issuer string
	// ClientID and ClientSecret are the console's registration.
	ClientID     string
	ClientSecret string
	// RedirectURL is where the provider sends the browser back.
	RedirectURL string
}

// OIDCAuthRequest is what one authorization request binds.
type OIDCAuthRequest struct {
	// State returns unchanged with the answer.
	State string
	// Nonce returns inside the ID token.
	Nonce string
	// CodeChallenge is the S256 PKCE challenge.
	CodeChallenge string
}

// OIDCClaims are the verified claims of an ID token.
type OIDCClaims struct {
	// Subject identifies the user at the provider.
	Subject string
	// Email is the address the provider asserts (may be empty).
	Email string
	// EmailUnverified is true when the provider says it did not verify it.
	EmailUnverified bool
	// Nonce is the nonce claim.
	Nonce string
	// MultiFactor is true when the amr claim reports a second factor.
	MultiFactor bool
}

// OIDCProvider speaks OpenID Connect to a customer's identity provider. The
// issuer URL is chosen by a customer, so implementations connect only to
// public addresses.
type OIDCProvider interface {
	// AuthorizationURL discovers the provider and returns where to send the
	// browser. Errors: ErrUnavailable when the provider cannot be reached or
	// its discovery document is not usable.
	AuthorizationURL(ctx context.Context, client OIDCClient, request OIDCAuthRequest) (string, error)
	// Exchange trades the code for an ID token and verifies its signature,
	// issuer, audience and expiry. The caller checks the nonce. Errors:
	// ErrUnauthenticated when the provider refuses the code or the token does
	// not verify; ErrUnavailable when the provider cannot be reached.
	Exchange(ctx context.Context, client OIDCClient, code, codeVerifier string) (OIDCClaims, error)
}
