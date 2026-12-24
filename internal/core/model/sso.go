package model

import "time"

// SSOConfig is the OpenID Connect identity provider of an organization.
type SSOConfig struct {
	// OrgID is the organization.
	OrgID OrgID
	// Issuer is the provider's issuer URL.
	Issuer string
	// ClientID identifies the console at the provider.
	ClientID string
	// ClientSecretSealed is the envelope-encrypted client secret.
	ClientSecretSealed []byte
	// EmailDomain is the one e-mail domain the provider may sign in; the
	// organization must hold it as a verified domain.
	EmailDomain string
	// DefaultRole is the role of a member added at first sign-in; never
	// owner.
	DefaultRole Role
	// Enabled turns single sign-on on.
	Enabled bool
	// TrustIDPMFA counts every sign-in through the provider as
	// multi-factor, for providers that do not report "mfa" in the amr claim.
	TrustIDPMFA bool
	// UpdatedBy is the owner who last changed it.
	UpdatedBy UserID
	// UpdatedAt is when.
	UpdatedAt time.Time
}

// SSOLogin is a sign-in waiting for the provider's answer. Only the SHA-256
// of the state is stored.
type SSOLogin struct {
	// StateHash is the SHA-256 of the state parameter (TokenHashLen bytes).
	StateHash []byte
	// OrgID is the organization whose provider was asked.
	OrgID OrgID
	// Nonce must come back in the ID token.
	Nonce string
	// CodeVerifier is the PKCE verifier of the token exchange.
	CodeVerifier string
	// CreatedAt is the start time.
	CreatedAt time.Time
	// ExpiresAt ends the sign-in.
	ExpiresAt time.Time
}
