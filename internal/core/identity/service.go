// Package identity is the console identity use case (PLAN.md §3 blocks 2
// and 15): sign-up with e-mail verification, password login with an
// optional TOTP second step, server-side sessions, password reset,
// organizations created from the console, memberships with roles and
// invitations.
//
// Every secret handed to a client (session, verification, reset, second-step
// and invitation tokens) is 32 random bytes of which only the SHA-256 is
// stored; passwords are Argon2id; TOTP secrets are sealed by the
// KeyManager. Answers never reveal whether an address has an account, and
// every step is rate limited per account and per client address.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Mail is one identity e-mail (verification, reset, invitation, notice).
// Text never contains a password; links carry their token in the URL
// fragment so it does not reach server logs.
type Mail struct {
	// To is the recipient.
	To string
	// Subject is the subject line.
	Subject string
	// Text is the plain-text body.
	Text string
	// IdempotencyKey makes a retried send a no-op.
	IdempotencyKey string
}

// Mailer sends identity e-mail. The production adapter submits it through
// the normal message path of the platform organization, so it passes the
// send policy like any other message.
type Mailer interface {
	// Send submits m.
	Send(ctx context.Context, m Mail) error
}

// Client describes the caller of a console request, for rate limits and the
// audit trail.
type Client struct {
	// IP is the client address as seen by the adapter (may be empty).
	IP string
	// UserAgent is the client's User-Agent (truncated when stored).
	UserAgent string
	// RequestID correlates with adapter logs.
	RequestID string
}

// Config tunes lifetimes, limits and links. Zero values take the defaults.
type Config struct {
	// SessionIdle ends a session that is not used (default 12h).
	SessionIdle time.Duration
	// SessionAbsolute ends a session regardless of use (default 7 days).
	SessionAbsolute time.Duration
	// SessionTouch is how often use extends the idle expiry (default 1m).
	SessionTouch time.Duration
	// VerifyTTL is the lifetime of an e-mail verification token (default 24h).
	VerifyTTL time.Duration
	// ResetTTL is the lifetime of a password reset token (default 30m).
	ResetTTL time.Duration
	// MFATTL is the time allowed between login steps (default 5m).
	MFATTL time.Duration
	// InviteTTL is the lifetime of an invitation (default 7 days).
	InviteTTL time.Duration
	// PasskeyChallengeTTL is how long a passkey ceremony may take between
	// its two steps (default 5m).
	PasskeyChallengeTTL time.Duration
	// Argon2 are the password hashing parameters (default
	// credential.DefaultParams).
	Argon2 credential.Params
	// Issuer names the service in authenticator apps (default "Concord").
	Issuer string
	// ConsoleURL is the console's base URL for links in e-mail (default
	// DefaultConsoleURL).
	ConsoleURL string
}

// DefaultConsoleURL is the console's URL when none is configured: the
// development server (`pnpm dev` in web/). It is also the passkey relying
// party origin, so tests that sign in with a passkey use it instead of a
// literal.
const DefaultConsoleURL = "http://localhost:5173"

func (c Config) withDefaults() Config {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&c.SessionIdle, 12*time.Hour)
	def(&c.SessionAbsolute, 7*24*time.Hour)
	def(&c.SessionTouch, time.Minute)
	def(&c.VerifyTTL, 24*time.Hour)
	def(&c.ResetTTL, 30*time.Minute)
	def(&c.MFATTL, 5*time.Minute)
	def(&c.InviteTTL, 7*24*time.Hour)
	def(&c.PasskeyChallengeTTL, 5*time.Minute)
	if c.Argon2 == (credential.Params{}) {
		c.Argon2 = credential.DefaultParams
	}
	if c.Issuer == "" {
		c.Issuer = "Concord"
	}
	if c.ConsoleURL == "" {
		c.ConsoleURL = DefaultConsoleURL
	}
	c.ConsoleURL = strings.TrimRight(c.ConsoleURL, "/")
	return c
}

// Deps are the service's ports.
type Deps struct {
	// Store holds users, sessions, tokens, memberships and invitations, and
	// creates organizations from the console with their owner.
	Store ports.IdentityStore
	// Tx writes organization audit events in the tenant's transaction.
	Tx ports.Transactor
	// Audit builds organization audit events.
	Audit *audit.Recorder
	// Keys seals TOTP secrets.
	Keys ports.KeyManager
	// Limiter enforces login, mail and invitation limits.
	Limiter ports.RateLimiter
	// Mailer sends identity e-mail.
	Mailer Mailer
	// IDs generates IDs.
	IDs ports.IDGenerator
	// Clock reads time.
	Clock ports.Clock
	// Logger receives operational logs (never addresses, tokens or codes).
	Logger *slog.Logger
	// Plans supplies the plan of a new organization (provision.NewOrganization);
	// nil leaves new organizations without a plan.
	Plans *plan.Catalog
	// Rand is the randomness source (default crypto/rand).
	Rand io.Reader
	// Spawn runs a background step (token issue and mail of sign-up,
	// resend and reset, which must not change how long the answer takes).
	// Nil runs it on a goroutine owned by the Service, which Close waits
	// for; tests pass a synchronous runner.
	Spawn func(step func())
}

// Service is the identity use case.
type Service struct {
	d         Deps
	cfg       Config
	dummyHash string
	bg        sync.WaitGroup
	slots     chan struct{}
	passkeys  *webauthn.WebAuthn
}

// New returns a Service. It hashes a random password once, so a login for
// an unknown address costs the same Argon2id work as a wrong password.
func New(deps Deps, cfg Config) (*Service, error) {
	if deps.Store == nil || deps.Tx == nil || deps.Audit == nil || deps.Keys == nil ||
		deps.Limiter == nil || deps.Mailer == nil || deps.IDs == nil || deps.Clock == nil || deps.Logger == nil {
		return nil, errors.New("identity: every dependency except Rand is required")
	}
	if deps.Rand == nil {
		deps.Rand = rand.Reader
	}
	cfg = cfg.withDefaults()
	var pw [32]byte
	if _, err := io.ReadFull(deps.Rand, pw[:]); err != nil {
		return nil, fmt.Errorf("identity: randomness: %w", err)
	}
	h, err := credential.HashSecret(pw[:], cfg.Argon2)
	if err != nil {
		return nil, fmt.Errorf("identity: dummy hash: %w", err)
	}
	passkeys, err := newRelyingParty(cfg)
	if err != nil {
		return nil, err
	}
	return &Service{d: deps, cfg: cfg, dummyHash: h, slots: make(chan struct{}, maxBackground), passkeys: passkeys}, nil
}

// later runs step after the caller has been answered, detached from the
// request's cancellation. Work that only happens for an existing account
// (issuing a token, sending mail) runs here, so the answer takes as long
// for an unknown address as for a known one. A failure is logged.
func (s *Service) later(ctx context.Context, operation string, step func(ctx context.Context) error) {
	detached := context.WithoutCancel(ctx)
	run := func() {
		ctx, cancel := context.WithTimeout(detached, backgroundTimeout)
		defer cancel()
		if err := step(ctx); err != nil {
			s.d.Logger.WarnContext(ctx, "identity background step failed", "op", operation, "error", err)
		}
	}
	if s.d.Spawn != nil {
		s.d.Spawn(run)
		return
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.d.Logger.WarnContext(ctx, "identity background step dropped", "op", operation, "reason", "busy")
		return
	}
	s.bg.Go(func() {
		defer func() { <-s.slots }()
		run()
	})
}

// Close waits for background steps to finish, or for ctx. Call it after
// the servers stopped taking requests.
func (s *Service) Close(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("identity: background steps still running: %w", ctx.Err())
	}
}

// Rate limits. Keys hash the address, so the limiter never holds PII.
var (
	limitLoginIP      = ports.RateLimit{Limit: 50, Window: 15 * time.Minute}
	limitLoginAccount = ports.RateLimit{Limit: 10, Window: 15 * time.Minute}
	limitMFA          = ports.RateLimit{Limit: 5, Window: 15 * time.Minute}
	limitSignupIP     = ports.RateLimit{Limit: 10, Window: time.Hour}
	limitResetIP      = ports.RateLimit{Limit: 20, Window: time.Hour}
	limitMailAccount  = ports.RateLimit{Limit: 5, Window: time.Hour}
	limitPassword     = ports.RateLimit{Limit: 5, Window: 15 * time.Minute}
	limitInviteOrg    = ports.RateLimit{Limit: 50, Window: 24 * time.Hour}
	limitInviteUser   = ports.RateLimit{Limit: 50, Window: 24 * time.Hour}
	limitCreateOrg    = ports.RateLimit{Limit: 10, Window: 24 * time.Hour}
	// limitTokenIP bounds attempts to use an e-mailed or second-step token
	// per client address, so unknown tokens cannot grow the identity trail
	// without bound.
	limitTokenIP = ports.RateLimit{Limit: 60, Window: 15 * time.Minute}
)

// Background work: at most maxBackground steps run at once (more are
// dropped and logged), each within backgroundTimeout.
const (
	maxBackground     = 256
	backgroundTimeout = 30 * time.Second
)

// Password policy (NIST SP 800-63B): length, not the address; no
// composition rules.
const (
	MinPasswordLen = 12
	MaxPasswordLen = 128
	maxUserAgent   = 256
	maxOrgName     = 100
)

func validatePassword(password, email string) error {
	n := utf8.RuneCountInString(password)
	if !utf8.ValidString(password) || n < MinPasswordLen || len(password) > MaxPasswordLen {
		return model.Invalid("password", "must be 12 to 128 characters")
	}
	if strings.EqualFold(password, email) {
		return model.Invalid("password", "must not be the e-mail address")
	}
	return nil
}

// reject is a refusal with a stable reason code.
func reject(r reason.Reason, msg string) error { return &model.RejectionError{Reason: r, Message: msg} }

// normalizeEmail validates and normalizes a sign-in address.
func normalizeEmail(addr string) (string, error) {
	out, err := model.NormalizeEmail(strings.TrimSpace(addr))
	if err != nil {
		return "", fmt.Errorf("identity: %w", err)
	}
	return out, nil
}

func emailKey(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(email)))
	return hex.EncodeToString(sum[:16])
}

// limit consumes one unit of key and turns a refusal into RATE_LIMITED with
// retry_after.
func (s *Service) limit(ctx context.Context, key string, l ports.RateLimit) error {
	d, err := s.d.Limiter.Allow(ctx, "identity:"+key, l, 1)
	if err != nil {
		return fmt.Errorf("identity: rate limiter: %w", errors.Join(model.ErrUnavailable, err))
	}
	if d.Allowed {
		return nil
	}
	secs := strconv.Itoa(max(1, int((d.RetryAfter+time.Second-1)/time.Second)))
	return &model.RejectionError{
		Reason:   reason.RateLimited,
		Message:  "too many attempts; retry after " + secs + " seconds",
		Metadata: map[string]string{"retry_after": secs},
	}
}

// event appends an identity audit event.
func (s *Service) event(ctx context.Context, c Client, user model.UserID, org model.OrgID, action, result string) error {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return fmt.Errorf("identity: new id: %w", err)
	}
	if err := s.d.Store.AppendIdentityEvent(ctx, model.IdentityEvent{
		ID: u, UserID: user, OrgID: org, Action: action, Result: result,
		IP: c.IP, RequestID: c.RequestID, OccurredAt: s.d.Clock.Now(),
	}); err != nil {
		return fmt.Errorf("identity: audit: %w", err)
	}
	return nil
}

// failed records a failure event and returns err; an audit failure is
// logged, not returned, so the caller still sees the generic answer.
func (s *Service) failed(ctx context.Context, c Client, user model.UserID, action string, err error) error {
	result := string(reason.Unauthenticated)
	if r, ok := reasonOf(err); ok {
		result = string(r)
	}
	if aerr := s.event(ctx, c, user, "", action, result); aerr != nil {
		s.d.Logger.WarnContext(ctx, "identity audit failed", "action", action, "error", aerr)
	}
	return err
}

func reasonOf(err error) (reason.Reason, bool) {
	var rej *model.RejectionError
	if errors.As(err, &rej) {
		return rej.Reason, true
	}
	return "", false
}

// mail sends m unless the per-address mail limit is spent; failures are
// logged and swallowed, so the caller's answer does not depend on whether
// the address has an account.
func (s *Service) mail(ctx context.Context, m Mail) {
	if err := s.limit(ctx, "mail:acct:"+emailKey(m.To), limitMailAccount); err != nil {
		s.d.Logger.InfoContext(ctx, "identity mail skipped", "reason", "rate_limited")
		return
	}
	if err := s.d.Mailer.Send(ctx, m); err != nil {
		s.d.Logger.WarnContext(ctx, "identity mail failed", "subject", m.Subject, "error", err)
	}
}

func (s *Service) link(path, token string) string {
	return s.cfg.ConsoleURL + path + "#token=" + token
}

func mailKey(purpose string, hash []byte) string {
	return "identity-" + purpose + "-" + hex.EncodeToString(hash[:16])
}

func (s *Service) newID() (model.UUID, error) {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.NilUUID, fmt.Errorf("identity: new id: %w", err)
	}
	return u, nil
}

// issueToken stores a single-use token for user and returns it.
func (s *Service) issueToken(ctx context.Context, kind Kind, purpose model.TokenPurpose, user model.UserID, ttl time.Duration) (string, []byte, error) {
	tok, hash, err := NewToken(kind, s.d.Rand)
	if err != nil {
		return "", nil, err
	}
	now := s.d.Clock.Now()
	if err := s.d.Store.CreateToken(ctx, model.IdentityToken{
		Hash: hash, UserID: user, Purpose: purpose, CreatedAt: now, ExpiresAt: now.Add(ttl),
	}); err != nil {
		return "", nil, fmt.Errorf("identity: store token: %w", err)
	}
	return tok, hash, nil
}

// SignUp creates an account and e-mails a verification link. The answer is
// the same whether or not the address already has an account (that owner
// gets a notice instead); only a malformed input or the per-address-of-client
// limit is reported. Everything after the insert runs in the background, so
// the answer takes as long either way.
//
// Signing up again for an address whose account is still unverified
// keeps neither registrant's password: the account gets a random one that
// nobody knows, its sessions and second step end, and the address gets a
// link to choose a password (a password-reset token, which also confirms
// the address). Whoever proves the mailbox chooses the password, so an
// earlier registrant cannot keep the account (account pre-hijacking), and
// a later one cannot plant a password the mailbox owner then confirms by
// following any verification link.
func (s *Service) SignUp(ctx context.Context, client Client, email, password string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	if err := validatePassword(password, email); err != nil {
		return err
	}
	if err := s.limit(ctx, "signup:ip:"+client.IP, limitSignupIP); err != nil {
		return s.failed(ctx, client, "", "identity.signup", err)
	}
	hash, err := credential.HashSecret([]byte(password), s.cfg.Argon2)
	if err != nil {
		return fmt.Errorf("identity: hash password: %w", err)
	}
	u, err := s.newID()
	if err != nil {
		return err
	}
	user := model.User{ID: model.NewUserID(u), Email: email, PasswordHash: hash, CreatedAt: s.d.Clock.Now()}
	switch err := s.d.Store.CreateUser(ctx, user); {
	case errors.Is(err, model.ErrConflict):
		s.later(ctx, "signup", func(ctx context.Context) error { return s.signUpTaken(ctx, client, email) })
		return nil
	case err != nil:
		return fmt.Errorf("identity: create user: %w", err)
	}
	s.later(ctx, "signup", func(ctx context.Context) error {
		if err := s.event(ctx, client, user.ID, "", "identity.signup", audit.ResultOK); err != nil {
			return err
		}
		return s.sendVerification(ctx, user)
	})
	return nil
}

// signUpTaken handles a sign-up for an address that has an account: a
// verified owner gets a notice; an unverified account gets a password
// nobody knows and the address a link to choose one.
func (s *Service) signUpTaken(ctx context.Context, client Client, email string) error {
	existing, err := s.d.Store.GetUserByEmail(ctx, email)
	if err != nil {
		return fmt.Errorf("identity: lookup: %w", err)
	}
	if !existing.EmailVerified() {
		unusable, err := s.unusableHash()
		if err != nil {
			return err
		}
		if err := s.resetUnverified(ctx, existing, unusable); err != nil {
			return err
		}
		if err := s.event(ctx, client, existing.ID, "", "identity.signup", "PASSWORD_CLEARED"); err != nil {
			return err
		}
		return s.sendFinishSignUp(ctx, existing)
	}
	s.mail(ctx, Mail{
		To:      existing.Email,
		Subject: "Sign-up attempt for your Concord account",
		Text: "Someone tried to create a Concord account with this address, which already has one.\n\n" +
			"If it was you, sign in or reset your password at " + s.cfg.ConsoleURL + "/reset-password\n" +
			"If not, you can ignore this message.\n",
		IdempotencyKey: "identity-signup-notice-" + string(existing.ID) + "-" + strconv.FormatInt(s.d.Clock.Now().Unix()/3600, 10),
	})
	return nil
}

// unusableHash hashes 32 random bytes that are then forgotten: a password
// hash nothing can match.
func (s *Service) unusableHash() (string, error) {
	var pw [32]byte
	if _, err := io.ReadFull(s.d.Rand, pw[:]); err != nil {
		return "", fmt.Errorf("identity: randomness: %w", err)
	}
	h, err := credential.HashSecret(pw[:], s.cfg.Argon2)
	if err != nil {
		return "", fmt.Errorf("identity: hash password: %w", err)
	}
	return h, nil
}

// sendFinishSignUp mails a contested, unverified account a link to choose
// its password (a password-reset token; completing it confirms the
// address).
func (s *Service) sendFinishSignUp(ctx context.Context, u model.User) error {
	tok, hash, err := s.issueToken(ctx, KindResetPass, model.TokenPasswordReset, u.ID, s.cfg.ResetTTL)
	if err != nil {
		return err
	}
	s.mail(ctx, Mail{
		To:      u.Email,
		Subject: "Finish setting up your Concord account",
		Text: "Someone, perhaps you, signed up for Concord with this address again before it was confirmed. " +
			"To keep the account safe, no password chosen at sign-up is kept.\n\n" +
			"To confirm your address and choose your password, open:\n\n" + s.link("/reset-password", tok) +
			"\n\nThe link expires in " + s.cfg.ResetTTL.String() + " and works once. " +
			"If you did not sign up, ignore this message.\n",
		IdempotencyKey: mailKey("finish-signup", hash),
	})
	return nil
}

// resetUnverified gives an unverified account a fresh start: hash (when
// set) becomes its password, and every session, pending reset or
// second-step token and any TOTP secret or recovery code ends.
func (s *Service) resetUnverified(ctx context.Context, u model.User, hash string) error {
	now := s.d.Clock.Now()
	if hash != "" {
		if err := s.d.Store.ChangePassword(ctx, u.ID, hash, now); err != nil {
			return fmt.Errorf("identity: replace password: %w", err)
		}
	} else if _, err := s.d.Store.RevokeUserSessions(ctx, u.ID, now); err != nil {
		return fmt.Errorf("identity: revoke sessions: %w", err)
	}
	if u.TOTPEnabled() || len(u.TOTPSealed) > 0 {
		if err := s.d.Store.DisableTOTP(ctx, u.ID); err != nil {
			return fmt.Errorf("identity: clear totp: %w", err)
		}
	}
	return nil
}

func (s *Service) sendVerification(ctx context.Context, u model.User) error {
	tok, hash, err := s.issueToken(ctx, KindVerifyEmail, model.TokenEmailVerify, u.ID, s.cfg.VerifyTTL)
	if err != nil {
		return err
	}
	s.mail(ctx, Mail{
		To:      u.Email,
		Subject: "Confirm your e-mail address for Concord",
		Text: "Confirm your address to finish setting up your Concord account:\n\n" +
			s.link("/verify-email", tok) + "\n\nThe link expires in " + s.cfg.VerifyTTL.String() +
			". If you did not sign up, ignore this message.\n",
		IdempotencyKey: mailKey("verify", hash),
	})
	return nil
}

// ResendVerification e-mails a new verification link when the address has
// an unverified account; the answer is the same in every case.
func (s *Service) ResendVerification(ctx context.Context, c Client, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	if err := s.limit(ctx, "signup:ip:"+c.IP, limitSignupIP); err != nil {
		return err
	}
	u, err := s.d.Store.GetUserByEmail(ctx, email)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("identity: lookup: %w", err)
	case u.EmailVerified():
		return nil
	}
	s.later(ctx, "resend_verification", func(ctx context.Context) error { return s.sendVerification(ctx, u) })
	return nil
}

// VerifyEmail consumes a verification token. An unknown, used or expired
// token is ErrUnauthenticated.
//
// The first verification is the first proof that the account's holder
// controls the mailbox, so nothing set up before it survives: every
// session ends and any TOTP secret or recovery code is cleared, before the
// address is marked verified and once more after (a login racing the
// verification ends too).
func (s *Service) VerifyEmail(ctx context.Context, client Client, token string) error {
	hash, err := ParseToken(KindVerifyEmail, token)
	if err != nil {
		return model.ErrUnauthenticated
	}
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return err
	}
	now := s.d.Clock.Now()
	t, err := s.d.Store.ConsumeToken(ctx, model.TokenEmailVerify, hash, now)
	if errors.Is(err, model.ErrNotFound) {
		return s.failed(ctx, client, "", "identity.verify_email", model.ErrUnauthenticated)
	} else if err != nil {
		return fmt.Errorf("identity: consume token: %w", err)
	}
	user, err := s.d.Store.GetUser(ctx, t.UserID)
	if err != nil {
		return fmt.Errorf("identity: user: %w", err)
	}
	if user.EmailVerified() {
		return s.event(ctx, client, user.ID, "", "identity.verify_email", audit.ResultOK)
	}
	if err := s.resetUnverified(ctx, user, ""); err != nil {
		return err
	}
	if err := s.d.Store.MarkEmailVerified(ctx, user.ID, now); err != nil {
		return fmt.Errorf("identity: verify: %w", err)
	}
	if _, err := s.d.Store.RevokeUserSessions(ctx, user.ID, s.d.Clock.Now()); err != nil {
		return fmt.Errorf("identity: revoke sessions: %w", err)
	}
	return s.event(ctx, client, user.ID, "", "identity.verify_email", audit.ResultOK)
}

// NewSession is a freshly issued session and its token (shown once, set as
// the cookie by the adapter).
type NewSession struct {
	// Token is the opaque session token.
	Token string
	// Session is the stored session.
	Session model.Session
}

// LoginResult is the outcome of the password step: a session, or, when the
// user has a second factor, a short-lived token for LoginMFA.
type LoginResult struct {
	// Session is set when login is complete.
	Session *NewSession
	// MFAToken is set when the second step is required.
	MFAToken string
	// TOTPAvailable and PasskeyAvailable say which second factors the user
	// can present for MFAToken (set with it).
	TOTPAvailable, PasskeyAvailable bool
}

// burnHash spends the Argon2id work of one password check, so a login for
// an unknown address takes as long as a wrong password.
func (s *Service) burnHash(password string) {
	ok, err := credential.VerifySecret(s.dummyHash, []byte(password[:min(len(password), MaxPasswordLen)]))
	_, _ = ok, err
}

// loginUser applies the login limits and finds the account of email; a
// malformed address is ErrNotFound like an unknown one.
func (s *Service) loginUser(ctx context.Context, c Client, email string) (model.User, error) {
	if err := s.limit(ctx, "login:ip:"+c.IP, limitLoginIP); err != nil {
		return model.User{}, s.failed(ctx, c, "", "identity.login", err)
	}
	norm, nerr := normalizeEmail(email)
	if nerr != nil {
		norm = email
	}
	if err := s.limit(ctx, "login:acct:"+emailKey(norm), limitLoginAccount); err != nil {
		return model.User{}, s.failed(ctx, c, "", "identity.login", err)
	}
	if nerr != nil {
		return model.User{}, model.ErrNotFound
	}
	u, err := s.d.Store.GetUserByEmail(ctx, norm)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return model.User{}, fmt.Errorf("identity: lookup: %w", err)
	}
	return u, err //nolint:wrapcheck // ErrNotFound from the store, compared by the caller.
}

// Login checks an address and password. Every failure (unknown address,
// wrong password, malformed input) is the same ErrUnauthenticated and costs
// the same Argon2id work; attempts are limited per client address and per
// account, failures included, and every attempt is audited.
func (s *Service) Login(ctx context.Context, client Client, email, password string) (LoginResult, error) {
	user, err := s.loginUser(ctx, client, email)
	if errors.Is(err, model.ErrNotFound) || len(password) > MaxPasswordLen {
		s.burnHash(password)
		return LoginResult{}, s.failed(ctx, client, "", "identity.login", model.ErrUnauthenticated)
	} else if err != nil {
		return LoginResult{}, err
	}
	encoded := user.PasswordHash
	if encoded == "" {
		encoded = s.dummyHash
	}
	ok, verr := credential.VerifySecret(encoded, []byte(password))
	if verr != nil || !ok || user.PasswordHash == "" {
		return LoginResult{}, s.failed(ctx, client, user.ID, "identity.login", model.ErrUnauthenticated)
	}
	if user.MFAEnabled() {
		tok, _, err := s.issueToken(ctx, KindMFALogin, model.TokenMFALogin, user.ID, s.cfg.MFATTL)
		if err != nil {
			return LoginResult{}, err
		}
		if err := s.event(ctx, client, user.ID, "", "identity.login", "MFA_REQUIRED"); err != nil {
			return LoginResult{}, err
		}
		return LoginResult{MFAToken: tok, TOTPAvailable: user.TOTPEnabled(), PasskeyAvailable: user.PasskeyEnabled}, nil
	}
	ns, err := s.newSession(ctx, client, user.ID, time.Time{})
	if err != nil {
		return LoginResult{}, err
	}
	if err := s.event(ctx, client, user.ID, "", "identity.login", audit.ResultOK); err != nil {
		return LoginResult{}, err
	}
	return LoginResult{Session: &ns}, nil
}

// LoginMFA completes a login with a TOTP code or, when code is empty, a
// recovery code. Failures are ErrUnauthenticated, limited per user.
func (s *Service) LoginMFA(ctx context.Context, client Client, mfaToken, code, recoveryCode string) (NewSession, error) {
	hash, err := ParseToken(KindMFALogin, mfaToken)
	if err != nil {
		return NewSession{}, model.ErrUnauthenticated
	}
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return NewSession{}, err
	}
	now := s.d.Clock.Now()
	loginToken, err := s.d.Store.GetToken(ctx, model.TokenMFALogin, hash, now)
	if errors.Is(err, model.ErrNotFound) {
		return NewSession{}, s.failed(ctx, client, "", "identity.login_mfa", model.ErrUnauthenticated)
	} else if err != nil {
		return NewSession{}, fmt.Errorf("identity: token: %w", err)
	}
	if err := s.secondFactor(ctx, client, loginToken.UserID, code, recoveryCode, "identity.login_mfa"); err != nil {
		return NewSession{}, err
	}
	if _, err := s.d.Store.ConsumeToken(ctx, model.TokenMFALogin, hash, now); errors.Is(err, model.ErrNotFound) {
		return NewSession{}, s.failed(ctx, client, loginToken.UserID, "identity.login_mfa", model.ErrUnauthenticated)
	} else if err != nil {
		return NewSession{}, fmt.Errorf("identity: consume token: %w", err)
	}
	ns, err := s.newSession(ctx, client, loginToken.UserID, now)
	if err != nil {
		return NewSession{}, err
	}
	return ns, s.event(ctx, client, loginToken.UserID, "", "identity.login_mfa", audit.ResultOK)
}

// secondFactor checks a TOTP code (advancing the replay step) or consumes a
// recovery code, under the per-user second-factor limit. A recovery code is
// accepted for any user with a second factor (TOTP or a passkey), so a lost
// passkey is not a lockout; a TOTP code needs TOTP.
func (s *Service) secondFactor(ctx context.Context, client Client, user model.UserID, code, recoveryCode, action string) error {
	if err := s.limit(ctx, "mfa:usr:"+string(user), limitMFA); err != nil {
		return s.failed(ctx, client, user, action, err)
	}
	account, err := s.d.Store.GetUser(ctx, user)
	if err != nil {
		return fmt.Errorf("identity: user: %w", err)
	}
	if !account.MFAEnabled() || (code != "" && !account.TOTPEnabled()) {
		return s.failed(ctx, client, user, action, model.ErrUnauthenticated)
	}
	now := s.d.Clock.Now()
	if code == "" {
		h, perr := ParseRecoveryCode(recoveryCode)
		if perr != nil {
			return s.failed(ctx, client, user, action, model.ErrUnauthenticated)
		}
		if err := s.d.Store.UseRecoveryCode(ctx, user, h, now); errors.Is(err, model.ErrNotFound) {
			return s.failed(ctx, client, user, action, model.ErrUnauthenticated)
		} else if err != nil {
			return fmt.Errorf("identity: recovery code: %w", err)
		}
		return s.event(ctx, client, user, "", actionRecoveryCodeUsed, audit.ResultOK)
	}
	secret, err := s.openTOTP(ctx, account)
	if err != nil {
		return err
	}
	step, ok := verifyTOTP(secret, code, now, account.TOTPLastStep)
	if !ok {
		return s.failed(ctx, client, user, action, model.ErrUnauthenticated)
	}
	if err := s.d.Store.AdvanceTOTPStep(ctx, user, step); errors.Is(err, model.ErrConflict) {
		return s.failed(ctx, client, user, action, model.ErrUnauthenticated)
	} else if err != nil {
		return fmt.Errorf("identity: totp step: %w", err)
	}
	return nil
}

func totpAAD(user model.UserID) []byte { return []byte("concord.identity.totp:" + string(user)) }

func (s *Service) openTOTP(ctx context.Context, u model.User) ([]byte, error) {
	secret, err := s.d.Keys.Decrypt(ctx, u.TOTPSealed, totpAAD(u.ID))
	if err != nil {
		return nil, fmt.Errorf("identity: open totp secret: %w", err)
	}
	return secret, nil
}

// newSession issues a session for user; mfaAt is when a second factor was
// presented (zero for password only).
func (s *Service) newSession(ctx context.Context, client Client, user model.UserID, mfaAt time.Time) (NewSession, error) {
	tok, hash, err := NewToken(KindSession, s.d.Rand)
	if err != nil {
		return NewSession{}, err
	}
	u, err := s.newID()
	if err != nil {
		return NewSession{}, err
	}
	now := s.d.Clock.Now()
	ua := client.UserAgent
	if len(ua) > maxUserAgent {
		ua = strings.ToValidUTF8(ua[:maxUserAgent], "")
	}
	sess := model.Session{
		ID: model.NewSessionID(u), UserID: user, TokenHash: hash, MFAAt: mfaAt, IP: client.IP, UserAgent: ua,
		CreatedAt: now, LastSeenAt: now, IdleExpiresAt: now.Add(s.cfg.SessionIdle),
		AbsoluteExpiresAt: now.Add(s.cfg.SessionAbsolute),
	}
	if sess.IdleExpiresAt.After(sess.AbsoluteExpiresAt) {
		sess.IdleExpiresAt = sess.AbsoluteExpiresAt
	}
	if err := s.d.Store.CreateSession(ctx, sess); err != nil {
		return NewSession{}, fmt.Errorf("identity: create session: %w", err)
	}
	return NewSession{Token: tok, Session: sess}, nil
}

// Current is an authenticated console session and its user.
type Current struct {
	// Session is the live session.
	Session model.Session
	// User is its user.
	User model.User
}

// Authenticate resolves a session token. A malformed, unknown, revoked or
// expired token is ErrUnauthenticated. Use extends the idle expiry at most
// once per SessionTouch, never past the absolute expiry.
func (s *Service) Authenticate(ctx context.Context, token string) (Current, error) {
	hash, err := ParseToken(KindSession, token)
	if err != nil {
		return Current{}, model.ErrUnauthenticated
	}
	sess, err := s.d.Store.GetSessionByTokenHash(ctx, hash)
	if errors.Is(err, model.ErrNotFound) {
		return Current{}, model.ErrUnauthenticated
	} else if err != nil {
		return Current{}, fmt.Errorf("identity: session: %w", err)
	}
	now := s.d.Clock.Now()
	if !sess.Live(now) {
		return Current{}, model.ErrUnauthenticated
	}
	user, err := s.d.Store.GetUser(ctx, sess.UserID)
	if errors.Is(err, model.ErrNotFound) {
		return Current{}, model.ErrUnauthenticated
	} else if err != nil {
		return Current{}, fmt.Errorf("identity: user: %w", err)
	}
	if now.Sub(sess.LastSeenAt) >= s.cfg.SessionTouch {
		idle := now.Add(s.cfg.SessionIdle)
		if idle.After(sess.AbsoluteExpiresAt) {
			idle = sess.AbsoluteExpiresAt
		}
		if err := s.d.Store.TouchSession(ctx, sess.ID, now, idle); errors.Is(err, model.ErrNotFound) {
			return Current{}, model.ErrUnauthenticated
		} else if err != nil {
			return Current{}, fmt.Errorf("identity: touch session: %w", err)
		}
		sess.LastSeenAt, sess.IdleExpiresAt = now, idle
	}
	return Current{Session: sess, User: user}, nil
}

// Logout revokes the session of token. An already unusable token is not an
// error (logging out twice is fine).
func (s *Service) Logout(ctx context.Context, c Client, token string) error {
	cur, err := s.Authenticate(ctx, token)
	if errors.Is(err, model.ErrUnauthenticated) {
		return nil
	} else if err != nil {
		return err
	}
	if err := s.d.Store.RevokeSession(ctx, cur.User.ID, cur.Session.ID, s.d.Clock.Now()); err != nil && !errors.Is(err, model.ErrNotFound) {
		return fmt.Errorf("identity: revoke session: %w", err)
	}
	return s.event(ctx, c, cur.User.ID, "", "identity.logout", audit.ResultOK)
}

// ListSessions lists the caller's live sessions.
func (s *Service) ListSessions(ctx context.Context, token string) (Current, []model.Session, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return Current{}, nil, err
	}
	list, err := s.d.Store.ListSessions(ctx, cur.User.ID, s.d.Clock.Now())
	if err != nil {
		return Current{}, nil, fmt.Errorf("identity: list sessions: %w", err)
	}
	for i := range list {
		list[i].TokenHash = nil
	}
	return cur, list, nil
}

// RevokeSession ends one of the caller's sessions; another user's session
// is ErrNotFound.
func (s *Service) RevokeSession(ctx context.Context, c Client, token string, id model.SessionID) error {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return err
	}
	if err := s.d.Store.RevokeSession(ctx, cur.User.ID, id, s.d.Clock.Now()); err != nil {
		return fmt.Errorf("identity: revoke session: %w", err)
	}
	return s.event(ctx, c, cur.User.ID, "", "identity.session_revoke", audit.ResultOK)
}

// reauth checks the caller's current password under the per-user limit.
func (s *Service) reauth(ctx context.Context, c Client, u model.User, password, action string) error {
	if err := s.limit(ctx, "password:usr:"+string(u.ID), limitPassword); err != nil {
		return s.failed(ctx, c, u.ID, action, err)
	}
	if u.PasswordHash == "" {
		return s.failed(ctx, c, u.ID, action, model.ErrUnauthenticated)
	}
	ok, err := credential.VerifySecret(u.PasswordHash, []byte(password))
	if err != nil || !ok {
		return s.failed(ctx, c, u.ID, action, model.ErrUnauthenticated)
	}
	return nil
}

// ChangePassword sets a new password after checking the current one. Every
// session of the user ends; the caller gets a new one.
func (s *Service) ChangePassword(ctx context.Context, client Client, token, current, next string) (NewSession, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return NewSession{}, err
	}
	if err := validatePassword(next, cur.User.Email); err != nil {
		return NewSession{}, err
	}
	if err := s.reauth(ctx, client, cur.User, current, "identity.password_change"); err != nil {
		return NewSession{}, err
	}
	if err := s.setPassword(ctx, cur.User, next); err != nil {
		return NewSession{}, err
	}
	ns, err := s.newSession(ctx, client, cur.User.ID, cur.Session.MFAAt)
	if err != nil {
		return NewSession{}, err
	}
	return ns, s.event(ctx, client, cur.User.ID, "", "identity.password_change", audit.ResultOK)
}

// EraseAccount erases the caller's own account (docs/COMPLIANCE.md section
// 2) once they have repeated their address and password. It is refused with
// ErrConflict while they are the only owner of an organization, which they
// must hand over or delete first. Each organization they were in records the
// removal under the opaque user ID.
func (s *Service) EraseAccount(ctx context.Context, client Client, token, confirmEmail, password string) error {
	const action = "identity.account_erase"
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return err
	}
	confirmed, err := normalizeEmail(confirmEmail)
	if err != nil || emailKey(confirmed) != emailKey(cur.User.Email) {
		return model.Invalid("confirm_email", "must be the account's address")
	}
	if err := s.reauth(ctx, client, cur.User, password, action); err != nil {
		return err
	}
	memberships, err := s.d.Store.ListUserMemberships(ctx, cur.User.ID)
	if err != nil {
		return fmt.Errorf("identity: memberships: %w", err)
	}
	uuid, err := cur.User.ID.UUID()
	if err != nil {
		return fmt.Errorf("identity: user id: %w", err)
	}
	if err := s.d.Store.EraseUser(ctx, cur.User.ID, "erased-"+uuid.String()+"@erased.invalid"); err != nil {
		return fmt.Errorf("identity: erase user: %w", err)
	}
	// The events carry no client address: the account is gone.
	anonymous := Client{RequestID: client.RequestID}
	var audited []error
	audited = append(audited, s.event(ctx, anonymous, cur.User.ID, "", action, audit.ResultOK))
	for i := range memberships {
		audited = append(audited, s.orgAudit(ctx, anonymous, memberships[i].OrgID, cur.User.ID, action))
	}
	return errors.Join(audited...)
}

// setPassword hashes and stores next (revoking every session and pending
// reset or login token) and notifies the user.
func (s *Service) setPassword(ctx context.Context, user model.User, next string) error {
	hash, err := credential.HashSecret([]byte(next), s.cfg.Argon2)
	if err != nil {
		return fmt.Errorf("identity: hash password: %w", err)
	}
	now := s.d.Clock.Now()
	if err := s.d.Store.ChangePassword(ctx, user.ID, hash, now); err != nil {
		return fmt.Errorf("identity: change password: %w", err)
	}
	s.mail(ctx, Mail{
		To:      user.Email,
		Subject: "Your Concord password was changed",
		Text: "The password of your Concord account was changed and every session was signed out.\n\n" +
			"If you did not do this, reset your password at " + s.cfg.ConsoleURL + "/reset-password now.\n",
		IdempotencyKey: "identity-password-changed-" + string(user.ID) + "-" + strconv.FormatInt(now.UnixNano(), 10),
	})
	return nil
}

// RequestPasswordReset e-mails a reset link when the address has an
// account; the answer is the same in every case, and so is the time it
// takes: the token and the mail are made in the background.
func (s *Service) RequestPasswordReset(ctx context.Context, client Client, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	if err := s.limit(ctx, "reset:ip:"+client.IP, limitResetIP); err != nil {
		return err
	}
	u, err := s.d.Store.GetUserByEmail(ctx, email)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("identity: lookup: %w", err)
	}
	s.later(ctx, "password_reset_request", func(ctx context.Context) error { return s.sendReset(ctx, client, u) })
	return nil
}

func (s *Service) sendReset(ctx context.Context, client Client, user model.User) error {
	tok, hash, err := s.issueToken(ctx, KindResetPass, model.TokenPasswordReset, user.ID, s.cfg.ResetTTL)
	if err != nil {
		return err
	}
	s.mail(ctx, Mail{
		To:      user.Email,
		Subject: "Reset your Concord password",
		Text: "Choose a new password for your Concord account:\n\n" + s.link("/reset-password", tok) +
			"\n\nThe link expires in " + s.cfg.ResetTTL.String() + " and works once. " +
			"If you did not ask for this, ignore this message; your password is unchanged.\n",
		IdempotencyKey: mailKey("reset", hash),
	})
	return s.event(ctx, client, user.ID, "", "identity.password_reset_request", audit.ResultOK)
}

// CompletePasswordReset consumes a reset token and sets a new password,
// ending every session. It also confirms the address (the link proved
// control of the mailbox); for an unverified account that is the first
// proof, so, as in VerifyEmail, any TOTP secret set up before it is
// cleared. A bad token is ErrUnauthenticated.
func (s *Service) CompletePasswordReset(ctx context.Context, client Client, token, next string) error {
	hash, err := ParseToken(KindResetPass, token)
	if err != nil {
		return model.ErrUnauthenticated
	}
	if err := s.limit(ctx, "token:ip:"+client.IP, limitTokenIP); err != nil {
		return err
	}
	now := s.d.Clock.Now()
	t, err := s.d.Store.GetToken(ctx, model.TokenPasswordReset, hash, now)
	if errors.Is(err, model.ErrNotFound) {
		return s.failed(ctx, client, "", "identity.password_reset", model.ErrUnauthenticated)
	} else if err != nil {
		return fmt.Errorf("identity: token: %w", err)
	}
	user, err := s.d.Store.GetUser(ctx, t.UserID)
	if err != nil {
		return fmt.Errorf("identity: user: %w", err)
	}
	if err := validatePassword(next, user.Email); err != nil {
		return err
	}
	if _, err := s.d.Store.ConsumeToken(ctx, model.TokenPasswordReset, hash, now); errors.Is(err, model.ErrNotFound) {
		return s.failed(ctx, client, user.ID, "identity.password_reset", model.ErrUnauthenticated)
	} else if err != nil {
		return fmt.Errorf("identity: consume token: %w", err)
	}
	if err := s.setPassword(ctx, user, next); err != nil {
		return err
	}
	if !user.EmailVerified() {
		if err := s.resetUnverified(ctx, user, ""); err != nil {
			return err
		}
		if err := s.d.Store.MarkEmailVerified(ctx, user.ID, now); err != nil {
			return fmt.Errorf("identity: verify: %w", err)
		}
	}
	return s.event(ctx, client, user.ID, "", "identity.password_reset", audit.ResultOK)
}

// Enrollment is a pending TOTP enrollment to show the user once.
type Enrollment struct {
	// Secret is the base32 secret for manual entry.
	Secret string
	// URI is the otpauth:// URI for a QR code.
	URI string
}

// EnrollTOTP starts TOTP enrollment after checking the password. It
// replaces any pending enrollment; an active one is ErrConflict. The
// address must be verified: an unverified registrant may not be the
// mailbox's owner and must not leave a second factor behind.
func (s *Service) EnrollTOTP(ctx context.Context, client Client, token, password string) (Enrollment, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return Enrollment{}, err
	}
	if err := requireVerified(cur.User); err != nil {
		return Enrollment{}, err
	}
	if cur.User.TOTPEnabled() {
		return Enrollment{}, reject(reason.AlreadyExists, "two-factor authentication is already on; disable it first")
	}
	if err := s.reauth(ctx, client, cur.User, password, "identity.totp_enroll"); err != nil {
		return Enrollment{}, err
	}
	secret, err := newTOTPSecret(s.d.Rand)
	if err != nil {
		return Enrollment{}, err
	}
	sealed, err := s.d.Keys.Encrypt(ctx, secret, totpAAD(cur.User.ID))
	if err != nil {
		return Enrollment{}, fmt.Errorf("identity: seal totp secret: %w", err)
	}
	if err := s.d.Store.PutPendingTOTP(ctx, cur.User.ID, sealed); err != nil {
		return Enrollment{}, fmt.Errorf("identity: store totp: %w", err)
	}
	return Enrollment{
		Secret: totpEncoding.EncodeToString(secret),
		URI:    totpURI(s.cfg.Issuer, cur.User.Email, secret),
	}, nil
}

// ConfirmTOTP turns a pending enrollment on with a current code, returns
// the recovery codes (shown once) and rotates the session: every session of
// the user ends and the caller gets a new one.
func (s *Service) ConfirmTOTP(ctx context.Context, client Client, token, code string) ([]string, NewSession, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return nil, NewSession{}, err
	}
	user := cur.User
	if err := requireVerified(user); err != nil {
		return nil, NewSession{}, err
	}
	if user.TOTPEnabled() || len(user.TOTPSealed) == 0 {
		return nil, NewSession{}, reject(reason.InvalidArgument, "there is no pending two-factor enrollment")
	}
	if err := s.limit(ctx, "mfa:usr:"+string(user.ID), limitMFA); err != nil {
		return nil, NewSession{}, s.failed(ctx, client, user.ID, "identity.totp_enable", err)
	}
	secret, err := s.openTOTP(ctx, user)
	if err != nil {
		return nil, NewSession{}, err
	}
	now := s.d.Clock.Now()
	step, ok := verifyTOTP(secret, code, now, 0)
	if !ok {
		return nil, NewSession{}, s.failed(ctx, client, user.ID, "identity.totp_enable", model.Invalid("code", "is not the current code"))
	}
	codes, hashes, err := s.newRecoveryCodes()
	if err != nil {
		return nil, NewSession{}, err
	}
	if err := s.d.Store.EnableTOTP(ctx, user.ID, step, now, hashes); err != nil {
		return nil, NewSession{}, fmt.Errorf("identity: enable totp: %w", err)
	}
	ns, err := s.rotate(ctx, client, user.ID, now)
	if err != nil {
		return nil, NewSession{}, err
	}
	return codes, ns, s.event(ctx, client, user.ID, "", "identity.totp_enable", audit.ResultOK)
}

// newRecoveryCodes draws RecoveryCodeCount codes and their hashes. The codes
// are shown to the user once; only the hashes are stored.
func (s *Service) newRecoveryCodes() (codes []string, hashes [][]byte, err error) {
	codes = make([]string, 0, RecoveryCodeCount)
	hashes = make([][]byte, 0, RecoveryCodeCount)
	for range RecoveryCodeCount {
		code, hash, err := newRecoveryCode(s.d.Rand)
		if err != nil {
			return nil, nil, err
		}
		codes, hashes = append(codes, code), append(hashes, hash)
	}
	return codes, hashes, nil
}

// DisableTOTP turns TOTP off after checking the password and a TOTP or
// recovery code, and rotates the session like ConfirmTOTP.
func (s *Service) DisableTOTP(ctx context.Context, client Client, token, password, code, recoveryCode string) (NewSession, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return NewSession{}, err
	}
	if !cur.User.TOTPEnabled() {
		return NewSession{}, reject(reason.InvalidArgument, "two-factor authentication is not on")
	}
	if err := s.reauth(ctx, client, cur.User, password, "identity.totp_disable"); err != nil {
		return NewSession{}, err
	}
	if err := s.secondFactor(ctx, client, cur.User.ID, code, recoveryCode, "identity.totp_disable"); err != nil {
		return NewSession{}, err
	}
	if err := s.d.Store.DisableTOTP(ctx, cur.User.ID); err != nil {
		return NewSession{}, fmt.Errorf("identity: disable totp: %w", err)
	}
	ns, err := s.rotate(ctx, client, cur.User.ID, time.Time{})
	if err != nil {
		return NewSession{}, err
	}
	return ns, s.event(ctx, client, cur.User.ID, "", "identity.totp_disable", audit.ResultOK)
}

// rotate ends every session of user and issues a new one.
func (s *Service) rotate(ctx context.Context, c Client, user model.UserID, mfaAt time.Time) (NewSession, error) {
	if _, err := s.d.Store.RevokeUserSessions(ctx, user, s.d.Clock.Now()); err != nil {
		return NewSession{}, fmt.Errorf("identity: revoke sessions: %w", err)
	}
	return s.newSession(ctx, c, user, mfaAt)
}

// RecoveryCodesLeft counts the caller's unused recovery codes.
func (s *Service) RecoveryCodesLeft(ctx context.Context, token string) (int, error) {
	cur, err := s.Authenticate(ctx, token)
	if err != nil {
		return 0, err
	}
	n, err := s.d.Store.CountRecoveryCodes(ctx, cur.User.ID)
	if err != nil {
		return 0, fmt.Errorf("identity: recovery codes: %w", err)
	}
	return n, nil
}
