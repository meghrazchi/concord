package ports

import (
	"context"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MaxSSOConfigsPerDomain bounds ListSSOConfigsByEmailDomain.
const MaxSSOConfigsPerDomain = 10

// SSOStore persists organizations' identity providers and the sign-ins on
// their way through one. It is part of IdentityStore.
type SSOStore interface {
	// PutSSOConfig creates or replaces the organization's provider. Errors:
	// ErrNotFound when the organization does not exist; ErrInvalid for an
	// empty OrgID, Issuer, ClientID, ClientSecretSealed or EmailDomain, a
	// default role that is unknown or owner, or a zero UpdatedAt.
	PutSSOConfig(ctx context.Context, config model.SSOConfig) error
	// GetSSOConfig returns the organization's provider. Errors: ErrNotFound.
	GetSSOConfig(ctx context.Context, orgID model.OrgID) (model.SSOConfig, error)
	// DeleteSSOConfig removes the organization's provider. Errors:
	// ErrNotFound.
	DeleteSSOConfig(ctx context.Context, orgID model.OrgID) error
	// ListSSOConfigsByEmailDomain returns the enabled providers of an e-mail
	// domain, newest first, at most MaxSSOConfigsPerDomain.
	ListSSOConfigsByEmailDomain(ctx context.Context, domain string) ([]model.SSOConfig, error)
	// CreateSSOLogin stores a pending sign-in and deletes those that expired
	// before login.CreatedAt. Errors: ErrNotFound when the organization does
	// not exist; ErrConflict when the hash exists; ErrInvalid for a hash that
	// is not model.TokenHashLen bytes, an empty OrgID, Nonce or CodeVerifier,
	// or a zero CreatedAt or ExpiresAt.
	CreateSSOLogin(ctx context.Context, login model.SSOLogin) error
	// ConsumeSSOLogin deletes the pending sign-in with the hash and returns
	// it, atomically: of concurrent calls exactly one succeeds. Errors:
	// ErrNotFound for an unknown, used or expired (at now) one.
	ConsumeSSOLogin(ctx context.Context, stateHash []byte, now time.Time) (model.SSOLogin, error)
}

// ValidateSSOConfig applies the input rules of PutSSOConfig for drivers.
func ValidateSSOConfig(c model.SSOConfig) error {
	switch {
	case c.OrgID == "" || c.Issuer == "" || c.ClientID == "" || len(c.ClientSecretSealed) == 0 || c.EmailDomain == "":
		return model.Invalid("sso", "organization, issuer, client ID, client secret and e-mail domain are required")
	case !c.DefaultRole.Valid() || c.DefaultRole == model.RoleOwner:
		return model.Invalid("default_role", "must be admin, developer, marketer or mailbox_user")
	case c.UpdatedAt.IsZero():
		return model.Invalid("updated_at", "is required")
	}
	return nil
}

// ValidateSSOLogin applies the input rules of CreateSSOLogin for drivers.
func ValidateSSOLogin(l model.SSOLogin) error {
	if len(l.StateHash) != model.TokenHashLen || l.OrgID == "" || l.Nonce == "" || l.CodeVerifier == "" ||
		l.CreatedAt.IsZero() || l.ExpiresAt.IsZero() {
		return model.Invalid("sso_login", "a 32-byte state hash, organization, nonce, verifier and times are required")
	}
	return nil
}
