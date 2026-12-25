package identity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Single sign-on with OpenID Connect (authorization code flow with PKCE).
//
// An owner registers the organization's provider for one e-mail domain the
// organization holds as a verified domain. A sign-in asks for an address,
// sends the browser to the provider of its domain and comes back with a
// code. The state is single use and also held in a cookie of the browser
// that started, so nobody can finish a sign-in in another browser (login
// CSRF); the nonce ties the ID token to this sign-in and PKCE ties the code
// to it. A first sign-in creates the account if needed and adds the member
// with the configured role (never owner). The session is an ordinary
// console session bound to the organization (access.go).

// SSOCallbackPath is where the provider sends the browser back, on the
// console's origin.
const SSOCallbackPath = "/console/v1/sso/callback"

// ssoLoginTTL is how long a sign-in may spend at the provider.
const ssoLoginTTL = 10 * time.Minute

// Bounds of a provider registration.
const (
	maxIssuerLen       = 512
	maxClientIDLen     = 256
	maxClientSecretLen = 1024
)

// Audit actions of single sign-on.
const (
	actionSSOConfigUpdate = "sso.config_update"
	actionSSOConfigDelete = "sso.config_delete"
	actionSSOLogin        = "identity.sso_login"
	actionSSOJoin         = "member.sso_join"
)

// SSOInput is a provider registration to store.
type SSOInput struct {
	// Issuer, ClientID and ClientSecret come from the provider. An empty
	// secret keeps the stored one while issuer and client ID stay the same.
	Issuer, ClientID, ClientSecret string
	// EmailDomain is the verified domain whose addresses may sign in.
	EmailDomain string
	// DefaultRole is the role of a member added at first sign-in.
	DefaultRole model.Role
	// Enabled turns single sign-on on; TrustIDPMFA counts every sign-in
	// through the provider as multi-factor.
	Enabled, TrustIDPMFA bool
}

// SSORedirect is where a started sign-in sends the browser.
type SSORedirect struct {
	// AuthorizationURL is the provider's page.
	AuthorizationURL string
	// State must be kept by the browser and presented again with the answer.
	State string
}

// SSORedirectURL is the redirect URI to register at the provider.
func (s *Service) SSORedirectURL() string { return s.cfg.ConsoleURL + SSOCallbackPath }

func ssoAAD(org model.OrgID) []byte { return []byte("concord.identity.sso:" + string(org)) }

// ssoOwner admits an owner signed in with their own credentials: the
// provider must not be able to change which provider signs people in.
func (s *Service) ssoOwner(ctx context.Context, token string, org model.OrgID) (Member, error) {
	member, err := s.authorizeMember(ctx, token, org, model.ScopeOrgWrite)
	if err != nil {
		return Member{}, err
	}
	if member.Membership.Role != model.RoleOwner || member.Current.Session.SSOOrgID != "" {
		return Member{}, reject(reason.UnauthorizedScope, "only an owner signed in with a password or passkey manages single sign-on")
	}
	if s.d.OIDC == nil {
		return Member{}, reject(reason.NotFound, "single sign-on is not available")
	}
	return member, nil
}

// SSOConfig returns the organization's provider, without the client secret
// (owner). An organization without a provider answers the zero value.
func (s *Service) SSOConfig(ctx context.Context, token string, org model.OrgID) (model.SSOConfig, error) {
	if _, err := s.ssoOwner(ctx, token, org); err != nil {
		return model.SSOConfig{}, err
	}
	config, err := s.d.Store.GetSSOConfig(ctx, org)
	if errors.Is(err, model.ErrNotFound) {
		return model.SSOConfig{}, nil
	} else if err != nil {
		return model.SSOConfig{}, fmt.Errorf("identity: sso config: %w", err)
	}
	config.ClientSecretSealed = nil
	return config, nil
}

func validIssuer(raw string) bool {
	issuer, err := url.Parse(raw)
	return err == nil && len(raw) <= maxIssuerLen && (issuer.Scheme == "https" || issuer.Scheme == "http") &&
		issuer.Host != "" && issuer.User == nil && issuer.RawQuery == "" && issuer.Fragment == ""
}

func validateSSOInput(in SSOInput) (SSOInput, error) {
	in.Issuer = strings.TrimSpace(in.Issuer)
	in.ClientID = strings.TrimSpace(in.ClientID)
	in.EmailDomain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(in.EmailDomain), "."))
	switch {
	case !validIssuer(in.Issuer):
		return in, model.Invalid("issuer", "must be the provider's issuer URL")
	case in.ClientID == "" || len(in.ClientID) > maxClientIDLen:
		return in, model.Invalid("client_id", "must be 1 to 256 characters")
	case len(in.ClientSecret) > maxClientSecretLen:
		return in, model.Invalid("client_secret", "is too long")
	case in.EmailDomain == "" || !strings.Contains(in.EmailDomain, "."):
		return in, model.Invalid("email_domain", "must be a domain name")
	case !in.DefaultRole.Valid() || in.DefaultRole == model.RoleOwner:
		return in, model.Invalid("default_role", "must be admin, developer, marketer or mailbox_user")
	}
	return in, nil
}

// holdsVerifiedDomain reports whether org holds name as a verified domain
// that it still proves to own.
func (s *Service) holdsVerifiedDomain(ctx context.Context, org model.OrgID, name string) (bool, error) {
	var holds bool
	err := s.d.Tx.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		organization, err := tx.Organizations.GetOrganization(ctx, org)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		if organization.Locked() {
			return nil
		}
		domain, err := tx.Domains.GetDomainByName(ctx, org, name)
		if errors.Is(err, model.ErrNotFound) {
			return nil
		} else if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		holds = domain.Status.CanSend() && domain.OwnershipMissingSince.IsZero()
		return nil
	})
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("identity: verified domain: %w", err)
	}
	return holds, nil
}

// PutSSOConfig creates or replaces the organization's provider (owner).
func (s *Service) PutSSOConfig(ctx context.Context, client Client, token string, org model.OrgID, in SSOInput) (model.SSOConfig, error) {
	member, err := s.ssoOwner(ctx, token, org)
	if err != nil {
		return model.SSOConfig{}, err
	}
	if in, err = validateSSOInput(in); err != nil {
		return model.SSOConfig{}, err
	}
	holds, err := s.holdsVerifiedDomain(ctx, org, in.EmailDomain)
	if err != nil {
		return model.SSOConfig{}, err
	}
	if !holds {
		return model.SSOConfig{}, reject(reason.DomainNotVerified, "add and verify the e-mail domain in this organization first")
	}
	sealed, err := s.sealedClientSecret(ctx, org, in)
	if err != nil {
		return model.SSOConfig{}, err
	}
	config := model.SSOConfig{
		OrgID: org, Issuer: in.Issuer, ClientID: in.ClientID, ClientSecretSealed: sealed, EmailDomain: in.EmailDomain,
		DefaultRole: in.DefaultRole, Enabled: in.Enabled, TrustIDPMFA: in.TrustIDPMFA,
		UpdatedBy: member.Current.User.ID, UpdatedAt: s.d.Clock.Now(),
	}
	if err := s.d.Store.PutSSOConfig(ctx, config); err != nil {
		return model.SSOConfig{}, fmt.Errorf("identity: store sso config: %w", err)
	}
	config.ClientSecretSealed = nil
	return config, s.orgAudit(ctx, client, org, member.Current.User.ID, actionSSOConfigUpdate)
}

// sealedClientSecret seals a new secret, or keeps the stored one for the
// same issuer and client ID (so it is never sent to a different provider).
func (s *Service) sealedClientSecret(ctx context.Context, org model.OrgID, in SSOInput) ([]byte, error) {
	if in.ClientSecret != "" {
		sealed, err := s.d.Keys.Encrypt(ctx, []byte(in.ClientSecret), ssoAAD(org))
		if err != nil {
			return nil, fmt.Errorf("identity: seal client secret: %w", err)
		}
		return sealed, nil
	}
	stored, err := s.d.Store.GetSSOConfig(ctx, org)
	if errors.Is(err, model.ErrNotFound) || (err == nil && (stored.Issuer != in.Issuer || stored.ClientID != in.ClientID)) {
		return nil, model.Invalid("client_secret", "is required for a new issuer or client ID")
	} else if err != nil {
		return nil, fmt.Errorf("identity: sso config: %w", err)
	}
	return stored.ClientSecretSealed, nil
}

// DeleteSSOConfig removes the organization's provider (owner). Its single
// sign-on sessions stop working at once.
func (s *Service) DeleteSSOConfig(ctx context.Context, client Client, token string, org model.OrgID) error {
	member, err := s.ssoOwner(ctx, token, org)
	if err != nil {
		return err
	}
	if err := s.d.Store.DeleteSSOConfig(ctx, org); err != nil {
		return fmt.Errorf("identity: delete sso config: %w", err)
	}
	return s.orgAudit(ctx, client, org, member.Current.User.ID, actionSSOConfigDelete)
}

// enabledSSOConfig returns the organization's provider; one that is off or
// gone is ErrUnauthenticated.
func (s *Service) enabledSSOConfig(ctx context.Context, org model.OrgID) (model.SSOConfig, error) {
	config, err := s.d.Store.GetSSOConfig(ctx, org)
	switch {
	case errors.Is(err, model.ErrNotFound) || (err == nil && !config.Enabled):
		return model.SSOConfig{}, model.ErrUnauthenticated
	case err != nil:
		return model.SSOConfig{}, fmt.Errorf("identity: sso config: %w", err)
	}
	return config, nil
}

// ssoStillAllowed ends the single sign-on sessions of an organization that
// turned its provider off or removed it.
func (s *Service) ssoStillAllowed(ctx context.Context, sess model.Session) error {
	if sess.SSOOrgID == "" {
		return nil
	}
	_, err := s.enabledSSOConfig(ctx, sess.SSOOrgID)
	return err
}

func emailDomain(email string) string {
	_, domain, _ := strings.Cut(email, "@")
	return strings.ToLower(domain)
}

var errNoSSO = reject(reason.NotFound, "single sign-on is not set up for this address")

// configFor returns the provider that signs in addresses of domain.
func (s *Service) configFor(ctx context.Context, domain string) (model.SSOConfig, error) {
	configs, err := s.d.Store.ListSSOConfigsByEmailDomain(ctx, domain)
	if err != nil {
		return model.SSOConfig{}, fmt.Errorf("identity: sso configs: %w", err)
	}
	for i := range configs {
		holds, err := s.holdsVerifiedDomain(ctx, configs[i].OrgID, domain)
		if err != nil {
			return model.SSOConfig{}, err
		}
		if holds {
			return configs[i], nil
		}
	}
	return model.SSOConfig{}, errNoSSO
}

func (s *Service) oidcClient(ctx context.Context, config model.SSOConfig) (ports.OIDCClient, error) {
	secret, err := s.d.Keys.Decrypt(ctx, config.ClientSecretSealed, ssoAAD(config.OrgID))
	if err != nil {
		return ports.OIDCClient{}, fmt.Errorf("identity: open client secret: %w", err)
	}
	return ports.OIDCClient{
		Issuer: config.Issuer, ClientID: config.ClientID, ClientSecret: string(secret), RedirectURL: s.SSORedirectURL(),
	}, nil
}

// pkceChallenge is the S256 challenge of a verifier (RFC 7636).
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BeginSSOLogin starts a sign-in for an address. Errors: ErrInvalid for a
// malformed address, NOT_FOUND when its domain has no single sign-on,
// RATE_LIMITED, ErrUnavailable when the provider cannot be reached.
func (s *Service) BeginSSOLogin(ctx context.Context, client Client, email string) (SSORedirect, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return SSORedirect{}, err
	}
	if err := s.limit(ctx, "sso:ip:"+client.IP, limitLoginIP); err != nil {
		return SSORedirect{}, err
	}
	if s.d.OIDC == nil {
		return SSORedirect{}, errNoSSO
	}
	config, err := s.configFor(ctx, emailDomain(email))
	if err != nil {
		return SSORedirect{}, err
	}
	oidcClient, err := s.oidcClient(ctx, config)
	if err != nil {
		return SSORedirect{}, err
	}
	state, stateHash, err := NewToken(KindSSOState, s.d.Rand)
	if err != nil {
		return SSORedirect{}, err
	}
	nonce, _, err := NewToken(KindSSOState, s.d.Rand)
	if err != nil {
		return SSORedirect{}, err
	}
	verifier, _, err := NewToken(KindSSOState, s.d.Rand)
	if err != nil {
		return SSORedirect{}, err
	}
	target, err := s.d.OIDC.AuthorizationURL(ctx, oidcClient, ports.OIDCAuthRequest{
		State: state, Nonce: nonce, CodeChallenge: pkceChallenge(verifier),
	})
	if err != nil {
		return SSORedirect{}, fmt.Errorf("identity: authorization url: %w", err)
	}
	now := s.d.Clock.Now()
	if err := s.d.Store.CreateSSOLogin(ctx, model.SSOLogin{
		StateHash: stateHash, OrgID: config.OrgID, Nonce: nonce, CodeVerifier: verifier,
		CreatedAt: now, ExpiresAt: now.Add(ssoLoginTTL),
	}); err != nil {
		return SSORedirect{}, fmt.Errorf("identity: store sso login: %w", err)
	}
	return SSORedirect{AuthorizationURL: target, State: state}, nil
}

// pendingSSOLogin consumes the sign-in the browser started.
func (s *Service) pendingSSOLogin(ctx context.Context, state, browserState string) (model.SSOLogin, error) {
	if state == "" || subtle.ConstantTimeCompare([]byte(state), []byte(browserState)) != 1 {
		return model.SSOLogin{}, model.ErrUnauthenticated
	}
	hash, err := ParseToken(KindSSOState, state)
	if err != nil {
		return model.SSOLogin{}, model.ErrUnauthenticated
	}
	login, err := s.d.Store.ConsumeSSOLogin(ctx, hash, s.d.Clock.Now())
	if errors.Is(err, model.ErrNotFound) {
		return model.SSOLogin{}, model.ErrUnauthenticated
	} else if err != nil {
		return model.SSOLogin{}, fmt.Errorf("identity: sso login: %w", err)
	}
	return login, nil
}

// assertedEmail checks the ID token against the sign-in and the provider's
// domain and returns the address it may sign in.
func (s *Service) assertedEmail(ctx context.Context, config model.SSOConfig, login model.SSOLogin, claims ports.OIDCClaims) (string, error) {
	if subtle.ConstantTimeCompare([]byte(claims.Nonce), []byte(login.Nonce)) != 1 || claims.EmailUnverified {
		return "", model.ErrUnauthenticated
	}
	email, err := normalizeEmail(claims.Email)
	if err != nil || emailDomain(email) != config.EmailDomain {
		return "", model.ErrUnauthenticated
	}
	holds, err := s.holdsVerifiedDomain(ctx, config.OrgID, config.EmailDomain)
	if err != nil {
		return "", err
	}
	if !holds {
		return "", model.ErrUnauthenticated
	}
	return email, nil
}

// CompleteSSOLogin finishes a sign-in with the provider's answer. Every
// refusal is ErrUnauthenticated.
func (s *Service) CompleteSSOLogin(ctx context.Context, client Client, state, browserState, code string) (NewSession, error) {
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return NewSession{}, err
	}
	if s.d.OIDC == nil {
		return NewSession{}, model.ErrUnauthenticated
	}
	login, err := s.pendingSSOLogin(ctx, state, browserState)
	if err != nil {
		return NewSession{}, s.failed(ctx, client, "", actionSSOLogin, err)
	}
	config, err := s.enabledSSOConfig(ctx, login.OrgID)
	if errors.Is(err, model.ErrUnauthenticated) {
		return NewSession{}, s.failed(ctx, client, "", actionSSOLogin, err)
	} else if err != nil {
		return NewSession{}, err
	}
	oidcClient, err := s.oidcClient(ctx, config)
	if err != nil {
		return NewSession{}, err
	}
	claims, err := s.d.OIDC.Exchange(ctx, oidcClient, code, login.CodeVerifier)
	if err != nil {
		return NewSession{}, s.failed(ctx, client, "", actionSSOLogin, fmt.Errorf("identity: exchange: %w", err))
	}
	email, err := s.assertedEmail(ctx, config, login, claims)
	if err != nil {
		return NewSession{}, s.failed(ctx, client, "", actionSSOLogin, err)
	}
	user, err := s.ssoUser(ctx, email)
	if err != nil {
		return NewSession{}, err
	}
	if err := s.ssoMember(ctx, client, config, user); err != nil {
		return NewSession{}, err
	}
	var mfaAt time.Time
	if claims.MultiFactor || config.TrustIDPMFA {
		mfaAt = s.d.Clock.Now()
	}
	session, err := s.issueSession(ctx, client, user.ID, mfaAt, config.OrgID)
	if err != nil {
		return NewSession{}, err
	}
	return session, s.orgAudit(ctx, client, config.OrgID, user.ID, actionSSOLogin)
}

// ssoUser returns the account of an address the provider vouched for,
// creating it without a password. An account nobody had confirmed keeps
// nothing its registrant set up (account pre-hijacking).
func (s *Service) ssoUser(ctx context.Context, email string) (model.User, error) {
	now := s.d.Clock.Now()
	user, err := s.d.Store.GetUserByEmail(ctx, email)
	if errors.Is(err, model.ErrNotFound) {
		id, err := s.newID()
		if err != nil {
			return model.User{}, err
		}
		user = model.User{ID: model.NewUserID(id), Email: email, EmailVerifiedAt: now, CreatedAt: now}
		if err := s.d.Store.CreateUser(ctx, user); err != nil {
			return model.User{}, fmt.Errorf("identity: create sso user: %w", err)
		}
		return user, nil
	} else if err != nil {
		return model.User{}, fmt.Errorf("identity: lookup: %w", err)
	}
	if user.EmailVerified() {
		return user, nil
	}
	unusable, err := s.unusableHash()
	if err != nil {
		return model.User{}, err
	}
	if err := s.resetUnverified(ctx, user, unusable); err != nil {
		return model.User{}, err
	}
	if err := s.d.Store.MarkEmailVerified(ctx, user.ID, now); err != nil {
		return model.User{}, fmt.Errorf("identity: verify: %w", err)
	}
	user.EmailVerifiedAt = now
	return user, nil
}

// ssoMember adds the user to the provider's organization with the default
// role when they are not a member yet; a member keeps their role.
func (s *Service) ssoMember(ctx context.Context, client Client, config model.SSOConfig, user model.User) error {
	_, err := s.d.Store.GetMembership(ctx, config.OrgID, user.ID)
	if err == nil {
		return nil
	} else if !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("identity: membership: %w", err)
	}
	err = s.d.Store.AddMembership(ctx, model.Membership{
		OrgID: config.OrgID, UserID: user.ID, Role: config.DefaultRole, CreatedAt: s.d.Clock.Now(),
	})
	if errors.Is(err, model.ErrConflict) {
		return nil
	} else if err != nil {
		return fmt.Errorf("identity: add member: %w", err)
	}
	return s.orgAudit(ctx, client, config.OrgID, user.ID, actionSSOJoin)
}
