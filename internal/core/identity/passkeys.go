package identity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Passkeys (WebAuthn, https://www.w3.org/TR/webauthn-3/) for the console.
//
// Policy, fixed here and not configurable:
//   - User verification is required in every ceremony, and credentials are
//     discoverable, so a passkey is "something you have" and "something you
//     are or know" in one step. A passkey sign-in therefore needs no second
//     factor and its session counts as MFA (Session.MFAAt is set), exactly
//     like a session that went through a TOTP code.
//   - A user with a passkey (or TOTP) must present a second factor after the
//     password; a passkey is accepted there too (BeginPasskeyLogin with the
//     second-step token).
//   - Every ceremony has a single-use challenge with a short lifetime
//     (Config.PasskeyChallengeTTL). The browser holds an opaque token; the
//     store holds its SHA-256 and the library's ceremony state, and deletes
//     the row when it answers, so a challenge can be answered once.
//   - A signature counter that does not advance (and is not the constant 0 of
//     authenticators without a counter) means the credential was probably
//     copied: the sign-in is refused, the passkey is flagged and stops
//     signing anyone in until the user removes it.
//   - No attestation is requested ("none"): the platform does not restrict
//     which authenticators a user may own.
//   - Adding or removing a passkey needs the account password and replaces
//     every session of the user, like turning TOTP on or off.

// Audit actions of the passkey ceremonies.
const (
	actionPasskeyAdd    = "identity.passkey_add"
	actionPasskeyRemove = "identity.passkey_remove"
	actionPasskeyUse    = "identity.passkey_use"
	// actionPasskeyClone is written when a passkey is flagged.
	actionPasskeyClone = "identity.passkey_clone_suspected"
	// actionRecoveryCodeUsed is written when a recovery code is spent.
	actionRecoveryCodeUsed = "identity.recovery_code_used"
)

// defaultPasskeyName names a passkey the user did not name.
const defaultPasskeyName = "Passkey"

// newRelyingParty configures the WebAuthn relying party from the console
// URL: the relying party ID is its host name and the only accepted origin is
// its origin. A host that is not a DNS name (an IP address) cannot be a
// relying party ID.
func newRelyingParty(cfg Config) (*webauthn.WebAuthn, error) {
	u, err := url.Parse(cfg.ConsoleURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("identity: ConsoleURL must be an absolute URL with a host name (passkeys)")
	}
	required := true
	relyingParty, err := webauthn.New(&webauthn.Config{
		RPID:                  u.Hostname(),
		RPDisplayName:         cfg.Issuer,
		RPOrigins:             []string{u.Scheme + "://" + u.Host},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: &required,
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Timeout: cfg.PasskeyChallengeTTL, TimeoutUVD: cfg.PasskeyChallengeTTL},
			Registration: webauthn.TimeoutConfig{Timeout: cfg.PasskeyChallengeTTL, TimeoutUVD: cfg.PasskeyChallengeTTL},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("identity: webauthn relying party: %w", err)
	}
	return relyingParty, nil
}

// passkeyOwner adapts a user and their passkeys to webauthn.User.
type passkeyOwner struct {
	user     model.User
	handle   []byte
	passkeys []model.Passkey
}

func newPasskeyOwner(user model.User, passkeys []model.Passkey) (passkeyOwner, error) {
	id, err := user.ID.UUID()
	if err != nil {
		return passkeyOwner{}, fmt.Errorf("identity: user id: %w", err)
	}
	return passkeyOwner{user: user, handle: id[:], passkeys: passkeys}, nil
}

// WebAuthnID is the user handle: the user's random UUID, which is not
// personal data and never changes.
func (o passkeyOwner) WebAuthnID() []byte { return o.handle }

// WebAuthnName is the account name the authenticator shows.
func (o passkeyOwner) WebAuthnName() string { return o.user.Email }

// WebAuthnDisplayName is the name the authenticator shows next to it.
func (o passkeyOwner) WebAuthnDisplayName() string { return o.user.Email }

// WebAuthnCredentials are the credentials allowed to sign the user in:
// passkeys flagged as possible clones are left out.
func (o passkeyOwner) WebAuthnCredentials() []webauthn.Credential {
	out := make([]webauthn.Credential, 0, len(o.passkeys))
	for i := range o.passkeys {
		if o.passkeys[i].Usable() {
			out = append(out, credentialOf(&o.passkeys[i]))
		}
	}
	return out
}

// credentialOf is the library's view of a stored passkey. Passkeys are only
// ever registered with user verification, so the flag is true.
func credentialOf(p *model.Passkey) webauthn.Credential {
	transports := make([]protocol.AuthenticatorTransport, 0, len(p.Transports))
	for _, t := range p.Transports {
		transports = append(transports, protocol.AuthenticatorTransport(t))
	}
	return webauthn.Credential{
		ID: p.CredentialID, PublicKey: p.PublicKey, AttestationType: p.AttestationType, Transport: transports,
		Flags: webauthn.CredentialFlags{
			UserPresent: true, UserVerified: true, BackupEligible: p.BackupEligible, BackupState: p.BackupState,
		},
		Authenticator: webauthn.Authenticator{AAGUID: p.AAGUID, SignCount: p.SignCount},
	}
}

// excluded lists the credentials the authenticator must not register again.
func excluded(passkeys []model.Passkey) []protocol.CredentialDescriptor {
	out := make([]protocol.CredentialDescriptor, 0, len(passkeys))
	for i := range passkeys {
		out = append(out, protocol.CredentialDescriptor{Type: protocol.PublicKeyCredentialType, CredentialID: passkeys[i].CredentialID})
	}
	return out
}

// PasskeyCeremony is the first step of a passkey ceremony.
type PasskeyCeremony struct {
	// ChallengeToken is the opaque single-use token the client returns with
	// the authenticator's answer ("cpkc_...").
	ChallengeToken string
	// OptionsJSON is the WebAuthn options for navigator.credentials, as the
	// JSON object {"publicKey": {...}}.
	OptionsJSON []byte
}

// startCeremony stores the library's session as a single-use challenge and
// returns the token that names it.
func (s *Service) startCeremony(ctx context.Context, purpose model.PasskeyPurpose, user model.UserID, session *webauthn.SessionData, options any) (PasskeyCeremony, error) {
	// The challenge's lifetime is the store's expires_at, checked against
	// this service's clock; the library would compare the wall clock.
	session.Expires = time.Time{}
	data, err := json.Marshal(session)
	if err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: encode passkey session: %w", err)
	}
	optionsJSON, err := json.Marshal(options)
	if err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: encode passkey options: %w", err)
	}
	token, hash, err := NewToken(KindPasskeyCeremony, s.d.Rand)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	now := s.d.Clock.Now()
	if err := s.d.Store.CreatePasskeyChallenge(ctx, model.PasskeyChallenge{
		TokenHash: hash, UserID: user, Purpose: purpose, SessionData: data,
		CreatedAt: now, ExpiresAt: now.Add(s.cfg.PasskeyChallengeTTL),
	}); err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: store passkey challenge: %w", err)
	}
	return PasskeyCeremony{ChallengeToken: token, OptionsJSON: optionsJSON}, nil
}

// takeCeremony consumes the challenge named by token: ErrNotFound when it
// is malformed, unknown, expired, already answered or for another purpose.
func (s *Service) takeCeremony(ctx context.Context, purpose model.PasskeyPurpose, token string) (model.PasskeyChallenge, webauthn.SessionData, error) {
	hash, err := ParseToken(KindPasskeyCeremony, token)
	if err != nil {
		return model.PasskeyChallenge{}, webauthn.SessionData{}, model.ErrNotFound
	}
	challenge, err := s.d.Store.ConsumePasskeyChallenge(ctx, purpose, hash, s.d.Clock.Now())
	if err != nil {
		return model.PasskeyChallenge{}, webauthn.SessionData{}, err //nolint:wrapcheck // ErrNotFound from the store, compared by the caller.
	}
	var session webauthn.SessionData
	if err := json.Unmarshal(challenge.SessionData, &session); err != nil {
		return model.PasskeyChallenge{}, webauthn.SessionData{}, fmt.Errorf("identity: decode passkey session: %w", err)
	}
	return challenge, session, nil
}

// BeginPasskeyRegistration starts adding a passkey to the signed-in user,
// after checking the password. The address must be verified.
func (s *Service) BeginPasskeyRegistration(ctx context.Context, client Client, token, password string) (PasskeyCeremony, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	if err := requireVerified(cur.User); err != nil {
		return PasskeyCeremony{}, err
	}
	if err := s.reauth(ctx, client, cur.User, password, actionPasskeyAdd); err != nil {
		return PasskeyCeremony{}, err
	}
	existing, err := s.d.Store.ListPasskeys(ctx, cur.User.ID)
	if err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: list passkeys: %w", err)
	}
	if len(existing) >= model.MaxPasskeysPerUser {
		return PasskeyCeremony{}, reject(reason.QuotaExceeded, "a user has at most 10 passkeys; remove one first")
	}
	owner, err := newPasskeyOwner(cur.User, existing)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	creation, session, err := s.passkeys.BeginRegistration(owner, webauthn.WithExclusions(excluded(existing)))
	if err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: begin passkey registration: %w", err)
	}
	return s.startCeremony(ctx, model.PasskeyRegister, cur.User.ID, session, creation)
}

// PasskeyAdded is the outcome of a registration: the passkey and the
// replacement session.
type PasskeyAdded struct {
	// Passkey is the new passkey.
	Passkey model.Passkey
	// Session replaces every session of the user.
	Session NewSession
	// RecoveryCodes are the new single-use recovery codes, shown once. They
	// are set only when this passkey is the user's first second factor; a
	// user who already has TOTP keeps the codes they have.
	RecoveryCodes []string
}

// FinishPasskeyRegistration verifies the authenticator's answer to a
// BeginPasskeyRegistration challenge, stores the passkey under name, ends
// every session of the user and returns a new one (an MFA session: the
// authenticator just verified the user). The challenge must have been
// issued to this user.
func (s *Service) FinishPasskeyRegistration(ctx context.Context, client Client, token, challengeToken, name string, credentialJSON []byte) (PasskeyAdded, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return PasskeyAdded{}, err
	}
	user := cur.User
	if err := requireVerified(user); err != nil {
		return PasskeyAdded{}, err
	}
	name, err = passkeyName(name)
	if err != nil {
		return PasskeyAdded{}, err
	}
	if err := s.limit(ctx, "passkey:usr:"+string(user.ID), limitMFA); err != nil {
		return PasskeyAdded{}, s.failed(ctx, client, user.ID, actionPasskeyAdd, err)
	}
	session, err := s.takeRegistrationCeremony(ctx, client, user.ID, challengeToken)
	if err != nil {
		return PasskeyAdded{}, err
	}
	passkey, err := s.verifyRegistration(ctx, client, user, name, session, credentialJSON)
	if err != nil {
		return PasskeyAdded{}, err
	}
	// The first second factor brings the recovery codes: without them a lost
	// passkey would lock the user out for good.
	var codes []string
	var hashes [][]byte
	if !user.MFAEnabled() {
		if codes, hashes, err = s.newRecoveryCodes(); err != nil {
			return PasskeyAdded{}, err
		}
	}
	now := passkey.CreatedAt
	if err := s.d.Store.CreatePasskey(ctx, passkey, hashes); errors.Is(err, model.ErrConflict) {
		return PasskeyAdded{}, s.refusedRegistration(ctx, client, user.ID, s.conflictingPasskey(ctx, user.ID))
	} else if err != nil {
		return PasskeyAdded{}, fmt.Errorf("identity: store passkey: %w", err)
	}
	ns, err := s.rotate(ctx, client, user.ID, now)
	if err != nil {
		return PasskeyAdded{}, err
	}
	return PasskeyAdded{Passkey: passkey, Session: ns, RecoveryCodes: codes}, s.event(ctx, client, user.ID, "", actionPasskeyAdd, audit.ResultOK)
}

// conflictingPasskey names why the store refused a new passkey: the user's
// limit, or a credential that is already registered.
func (s *Service) conflictingPasskey(ctx context.Context, user model.UserID) error {
	if owned, err := s.d.Store.ListPasskeys(ctx, user); err == nil && len(owned) >= model.MaxPasskeysPerUser {
		return reject(reason.QuotaExceeded, "a user has at most 10 passkeys; remove one first")
	}
	return reject(reason.AlreadyExists, "this passkey is already registered")
}

// takeRegistrationCeremony consumes the registration challenge named by
// challengeToken. An unknown, expired, spent or foreign one is refused alike
// (a foreign one is spent too, and the caller learns nothing about whose it
// was).
func (s *Service) takeRegistrationCeremony(ctx context.Context, client Client, user model.UserID, challengeToken string) (webauthn.SessionData, error) {
	challenge, session, err := s.takeCeremony(ctx, model.PasskeyRegister, challengeToken)
	if errors.Is(err, model.ErrNotFound) || (err == nil && challenge.UserID != user) {
		return webauthn.SessionData{}, s.refusedRegistration(ctx, client, user, errChallengeGone)
	} else if err != nil {
		return webauthn.SessionData{}, err
	}
	return session, nil
}

// verifyRegistration checks the authenticator's answer against the ceremony
// session and returns the passkey to store. User verification is required
// by the session and checked again here.
func (s *Service) verifyRegistration(ctx context.Context, client Client, user model.User, name string, session webauthn.SessionData, credentialJSON []byte) (model.Passkey, error) {
	existing, err := s.d.Store.ListPasskeys(ctx, user.ID)
	if err != nil {
		return model.Passkey{}, fmt.Errorf("identity: list passkeys: %w", err)
	}
	owner, err := newPasskeyOwner(user, existing)
	if err != nil {
		return model.Passkey{}, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(credentialJSON)
	if err != nil {
		return model.Passkey{}, s.refusedRegistration(ctx, client, user.ID, errCredentialRefused)
	}
	created, err := s.passkeys.CreateCredential(owner, session, parsed)
	if err != nil || !created.Flags.UserVerified {
		return model.Passkey{}, s.refusedRegistration(ctx, client, user.ID, errCredentialRefused)
	}
	id, err := s.newID()
	if err != nil {
		return model.Passkey{}, err
	}
	return model.Passkey{
		ID: model.NewPasskeyID(id), UserID: user.ID, CredentialID: created.ID, PublicKey: created.PublicKey, Name: name,
		AttestationType: created.AttestationType, AAGUID: created.Authenticator.AAGUID,
		Transports: transportNames(created.Transport), SignCount: created.Authenticator.SignCount,
		BackupEligible: created.Flags.BackupEligible, BackupState: created.Flags.BackupState, CreatedAt: s.d.Clock.Now(),
	}, nil
}

// refusedRegistration records a refused registration step under the reason
// of err (an invalid ceremony answer is INVALID_ARGUMENT, not a failed login)
// and returns err.
func (s *Service) refusedRegistration(ctx context.Context, c Client, user model.UserID, err error) error {
	result := string(reason.InvalidArgument)
	if r, ok := reasonOf(err); ok {
		result = string(r)
	}
	if aerr := s.event(ctx, c, user, "", actionPasskeyAdd, result); aerr != nil {
		s.d.Logger.WarnContext(ctx, "identity audit failed", "action", actionPasskeyAdd, "error", aerr)
	}
	return err
}

var (
	errChallengeGone     = model.Invalid("challenge", "is unknown, expired or already used")
	errCredentialRefused = model.Invalid("credential", "was refused by the relying party checks")
)

// passkeyName trims name and defaults it.
func passkeyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return defaultPasskeyName, nil
	case len(name) > model.MaxPasskeyNameLen || !utf8.ValidString(name):
		return "", model.Invalid("name", "must be at most 100 bytes of text")
	}
	return name, nil
}

func transportNames(transports []protocol.AuthenticatorTransport) []string {
	out := make([]string, 0, len(transports))
	for _, t := range transports {
		out = append(out, string(t))
	}
	return out
}

// BeginPasskeyLogin starts a passkey sign-in. Without mfaToken it is a
// usernameless sign-in (the authenticator offers its passkeys for this site).
// With the mfaToken of a password login it is that login's second step, and
// only the user's own passkeys are offered. Nothing here reveals whether an
// address has an account.
func (s *Service) BeginPasskeyLogin(ctx context.Context, client Client, mfaToken string) (PasskeyCeremony, error) {
	if err := s.limit(ctx, "login:ip:"+client.IP, limitLoginIP); err != nil {
		return PasskeyCeremony{}, s.failed(ctx, client, "", actionPasskeyUse, err)
	}
	if mfaToken == "" {
		assertion, session, err := s.passkeys.BeginDiscoverableLogin()
		if err != nil {
			return PasskeyCeremony{}, fmt.Errorf("identity: begin passkey login: %w", err)
		}
		return s.startCeremony(ctx, model.PasskeyLogin, "", session, assertion)
	}
	mfaHash, err := ParseToken(KindMFALogin, mfaToken)
	if err != nil {
		return PasskeyCeremony{}, s.failed(ctx, client, "", actionPasskeyUse, model.ErrUnauthenticated)
	}
	login, err := s.pendingSecondStep(ctx, client, mfaHash)
	if err != nil {
		return PasskeyCeremony{}, s.auditRefusal(ctx, client, "", err)
	}
	owner, err := s.passkeyOwnerOf(ctx, login.UserID)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	if len(owner.WebAuthnCredentials()) == 0 {
		return PasskeyCeremony{}, s.failed(ctx, client, login.UserID, actionPasskeyUse, model.ErrUnauthenticated)
	}
	assertion, session, err := s.passkeys.BeginLogin(owner)
	if err != nil {
		return PasskeyCeremony{}, fmt.Errorf("identity: begin passkey login: %w", err)
	}
	return s.startCeremony(ctx, model.PasskeyMFA, login.UserID, session, assertion)
}

// pendingSecondStep finds the unused, unexpired second-step token without
// consuming it. An unusable token is ErrUnauthenticated, not yet audited.
func (s *Service) pendingSecondStep(ctx context.Context, client Client, hash []byte) (model.IdentityToken, error) {
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return model.IdentityToken{}, err
	}
	login, err := s.d.Store.GetToken(ctx, model.TokenMFALogin, hash, s.d.Clock.Now())
	if errors.Is(err, model.ErrNotFound) {
		return model.IdentityToken{}, model.ErrUnauthenticated
	} else if err != nil {
		return model.IdentityToken{}, fmt.Errorf("identity: token: %w", err)
	}
	return login, nil
}

// passkeyOwnerOf loads a user with their passkeys.
func (s *Service) passkeyOwnerOf(ctx context.Context, id model.UserID) (passkeyOwner, error) {
	user, err := s.d.Store.GetUser(ctx, id)
	if err != nil {
		return passkeyOwner{}, fmt.Errorf("identity: user: %w", err)
	}
	passkeys, err := s.d.Store.ListPasskeys(ctx, id)
	if err != nil {
		return passkeyOwner{}, fmt.Errorf("identity: list passkeys: %w", err)
	}
	return newPasskeyOwner(user, passkeys)
}

// FinishPasskeyLogin verifies the authenticator's answer to a
// BeginPasskeyLogin challenge and returns an MFA session. Pass the same
// mfaToken as to BeginPasskeyLogin (empty for a usernameless sign-in); it is
// consumed. Every failure (unknown, replayed or expired challenge, a
// credential of another user, a bad signature, a flagged passkey) is
// ErrUnauthenticated and audited.
func (s *Service) FinishPasskeyLogin(ctx context.Context, client Client, challengeToken, mfaToken string, credentialJSON []byte) (NewSession, error) {
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return NewSession{}, err
	}
	purpose := model.PasskeyLogin
	var mfaHash []byte
	if mfaToken != "" {
		purpose = model.PasskeyMFA
		var err error
		if mfaHash, err = ParseToken(KindMFALogin, mfaToken); err != nil {
			return NewSession{}, s.failed(ctx, client, "", actionPasskeyUse, model.ErrUnauthenticated)
		}
	}
	challenge, session, err := s.takeCeremony(ctx, purpose, challengeToken)
	if errors.Is(err, model.ErrNotFound) {
		return NewSession{}, s.failed(ctx, client, "", actionPasskeyUse, model.ErrUnauthenticated)
	} else if err != nil {
		return NewSession{}, err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(credentialJSON)
	if err != nil {
		return NewSession{}, s.failed(ctx, client, challenge.UserID, actionPasskeyUse, model.ErrUnauthenticated)
	}
	owner, credential, err := s.verifyAssertion(ctx, client, challenge, session, mfaHash, parsed)
	if err != nil {
		return NewSession{}, err
	}
	user := owner.user.ID
	if err := s.recordPasskeyUse(ctx, client, owner, credential); err != nil {
		return NewSession{}, err
	}
	if mfaHash != nil {
		if _, err := s.d.Store.ConsumeToken(ctx, model.TokenMFALogin, mfaHash, s.d.Clock.Now()); errors.Is(err, model.ErrNotFound) {
			return NewSession{}, s.failed(ctx, client, user, actionPasskeyUse, model.ErrUnauthenticated)
		} else if err != nil {
			return NewSession{}, fmt.Errorf("identity: consume token: %w", err)
		}
	}
	ns, err := s.newSession(ctx, client, user, s.d.Clock.Now())
	if err != nil {
		return NewSession{}, err
	}
	return ns, s.event(ctx, client, user, "", actionPasskeyUse, audit.ResultOK)
}

// verifyAssertion checks the signature and finds whose passkey signed it.
func (s *Service) verifyAssertion(ctx context.Context, client Client, challenge model.PasskeyChallenge, session webauthn.SessionData, mfaHash []byte, parsed *protocol.ParsedCredentialAssertionData) (passkeyOwner, *webauthn.Credential, error) {
	var (
		owner      passkeyOwner
		credential *webauthn.Credential
		err        error
	)
	if challenge.Purpose == model.PasskeyMFA {
		owner, credential, err = s.verifySecondStep(ctx, client, challenge, session, mfaHash, parsed)
	} else {
		owner, credential, err = s.verifyUsernameless(ctx, session, parsed)
	}
	if err != nil {
		return passkeyOwner{}, nil, s.auditRefusal(ctx, client, owner.user.ID, err)
	}
	return owner, credential, nil
}

// auditRefusal records a refused passkey sign-in and returns err. Only a
// refusal (ErrUnauthenticated) is a sign-in failure to audit; a rate limit
// or an infrastructure error is returned as it is.
func (s *Service) auditRefusal(ctx context.Context, client Client, user model.UserID, err error) error {
	if errors.Is(err, model.ErrUnauthenticated) {
		return s.failed(ctx, client, user, actionPasskeyUse, err)
	}
	return err
}

// verifySecondStep checks an assertion for a password login that waits for
// its second factor: the second-step token and the challenge must name the
// same user, and only that user's passkeys can sign.
func (s *Service) verifySecondStep(ctx context.Context, client Client, challenge model.PasskeyChallenge, session webauthn.SessionData, mfaHash []byte, parsed *protocol.ParsedCredentialAssertionData) (passkeyOwner, *webauthn.Credential, error) {
	login, err := s.pendingSecondStep(ctx, client, mfaHash)
	if err != nil {
		return passkeyOwner{}, nil, err
	}
	if login.UserID != challenge.UserID {
		return passkeyOwner{}, nil, model.ErrUnauthenticated
	}
	if err := s.limit(ctx, "mfa:usr:"+string(login.UserID), limitMFA); err != nil {
		return passkeyOwner{}, nil, err
	}
	owner, err := s.passkeyOwnerOf(ctx, login.UserID)
	if err != nil {
		return passkeyOwner{}, nil, err
	}
	credential, err := s.passkeys.ValidateLogin(owner, session, parsed)
	if err != nil {
		return owner, nil, model.ErrUnauthenticated
	}
	return owner, credential, nil
}

// verifyUsernameless checks an assertion whose authenticator names the user
// (the user handle). The credential must belong to that user.
func (s *Service) verifyUsernameless(ctx context.Context, session webauthn.SessionData, parsed *protocol.ParsedCredentialAssertionData) (passkeyOwner, *webauthn.Credential, error) {
	var (
		owner     passkeyOwner
		lookupErr error
	)
	findUser := func(_, userHandle []byte) (webauthn.User, error) {
		var handle model.UUID
		if len(userHandle) != len(handle) {
			return nil, model.ErrNotFound
		}
		copy(handle[:], userHandle)
		found, err := s.passkeyOwnerOf(ctx, model.NewUserID(handle))
		if err != nil {
			lookupErr = err
			return nil, err
		}
		owner = found
		return found, nil
	}
	_, credential, err := s.passkeys.ValidatePasskeyLogin(findUser, session, parsed)
	switch {
	case err == nil:
		return owner, credential, nil
	case lookupErr != nil && !errors.Is(lookupErr, model.ErrNotFound):
		return passkeyOwner{}, nil, lookupErr // the store failed: not the user's fault
	default:
		return owner, nil, model.ErrUnauthenticated
	}
}

// recordPasskeyUse applies the signature counter policy after a valid
// assertion: a counter that did not advance flags the passkey as a possible
// clone and refuses the sign-in; otherwise the new counter is recorded
// (compare-and-set, so two racing sign-ins with the same counter cannot
// both pass).
func (s *Service) recordPasskeyUse(ctx context.Context, client Client, owner passkeyOwner, credential *webauthn.Credential) error {
	user := owner.user.ID
	var stored model.Passkey
	for i := range owner.passkeys {
		if owner.passkeys[i].HasCredentialID(credential.ID) {
			stored = owner.passkeys[i]
		}
	}
	if stored.ID == "" {
		return s.failed(ctx, client, user, actionPasskeyUse, model.ErrUnauthenticated)
	}
	now := s.d.Clock.Now()
	err := model.ErrConflict
	if !credential.Authenticator.CloneWarning {
		err = s.d.Store.RecordPasskeyUse(ctx, stored.ID, credential.Authenticator.SignCount, credential.Flags.BackupState, now)
	}
	if errors.Is(err, model.ErrConflict) {
		if ferr := s.d.Store.FlagPasskeyClone(ctx, stored.ID, now); ferr != nil {
			s.d.Logger.WarnContext(ctx, "identity passkey clone flag failed", "error", ferr)
		}
		if aerr := s.event(ctx, client, user, "", actionPasskeyClone, audit.ResultOK); aerr != nil {
			s.d.Logger.WarnContext(ctx, "identity audit failed", "action", actionPasskeyClone, "error", aerr)
		}
		return s.failed(ctx, client, user, actionPasskeyUse, model.ErrUnauthenticated)
	} else if err != nil {
		return fmt.Errorf("identity: record passkey use: %w", err)
	}
	return nil
}

// ListPasskeys lists the caller's passkeys.
func (s *Service) ListPasskeys(ctx context.Context, token string) ([]model.Passkey, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return nil, err
	}
	list, err := s.d.Store.ListPasskeys(ctx, cur.User.ID)
	if err != nil {
		return nil, fmt.Errorf("identity: list passkeys: %w", err)
	}
	for i := range list {
		list[i].PublicKey, list[i].CredentialID = nil, nil
	}
	return list, nil
}

// DeletePasskey removes one of the caller's passkeys after checking the
// password, ends every session of the user and returns a new one. Another
// user's passkey is ErrNotFound.
func (s *Service) DeletePasskey(ctx context.Context, client Client, token string, id model.PasskeyID, password string) (NewSession, error) {
	cur, err := s.authenticateAccount(ctx, token)
	if err != nil {
		return NewSession{}, err
	}
	if err := s.reauth(ctx, client, cur.User, password, actionPasskeyRemove); err != nil {
		return NewSession{}, err
	}
	if err := s.d.Store.DeletePasskey(ctx, cur.User.ID, id); err != nil {
		return NewSession{}, fmt.Errorf("identity: delete passkey: %w", err)
	}
	ns, err := s.rotate(ctx, client, cur.User.ID, time.Time{})
	if err != nil {
		return NewSession{}, err
	}
	return ns, s.event(ctx, client, cur.User.ID, "", actionPasskeyRemove, audit.ResultOK)
}

var _ webauthn.User = passkeyOwner{}
