package identity

import (
	"crypto/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func requireReason(t *testing.T, err error, r reason.Reason) {
	t.Helper()
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, r, rej.Reason)
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{}, Config{})
	require.Error(t, err)
	f := newFixture(t)
	d := f.deps
	d.Rand = emptyRand{}
	_, err = New(d, Config{Argon2: cheap})
	require.Error(t, err)
	_, err = New(f.deps, Config{Argon2: credential.Params{Memory: 64, Threads: 1}})
	require.Error(t, err)
	cfg := Config{}.withDefaults()
	assert.Equal(t, 12*time.Hour, cfg.SessionIdle)
	assert.Equal(t, "Concord", cfg.Issuer)
	assert.Equal(t, "http://localhost:3000", cfg.ConsoleURL)
}

func TestSignUpVerifyLogin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "Ann@Example.COM", pw))
	m := f.mail.last(t, "Ann@example.com")
	assert.NotContains(t, m.Text, pw, "the body never contains the password")
	assert.Contains(t, m.Text, "https://console.example.test/verify-email#token=cver_")
	u, err := f.store.GetUserByEmail(ctx, "ann@example.com")
	require.NoError(t, err)
	assert.False(t, u.EmailVerified())
	assert.True(t, strings.HasPrefix(u.PasswordHash, "$argon2id$"))

	res, err := f.svc.Login(ctx, f.c, "ann@example.com", pw)
	require.NoError(t, err, "login works before verification")
	require.NotNil(t, res.Session)

	tok := tokenIn(t, m)
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, tok))
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), model.ErrUnauthenticated, "single use")
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, "garbage"), model.ErrUnauthenticated)
	u, err = f.store.GetUser(ctx, u.ID)
	require.NoError(t, err)
	assert.True(t, u.EmailVerified())

	// Verification ends every session opened before it.
	_, err = f.svc.Authenticate(ctx, res.Session.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	res, err = f.svc.Login(ctx, f.c, "ann@example.com", pw)
	require.NoError(t, err)
	cur, err := f.svc.Authenticate(ctx, res.Session.Token)
	require.NoError(t, err)
	assert.Equal(t, u.ID, cur.User.ID)
	assert.Equal(t, "192.0.2.1", cur.Session.IP)
}

func TestSignUpValidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "not-an-address", pw), model.ErrInvalid)
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "a@example.com", "short"), model.ErrInvalid)
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "a@example.com", strings.Repeat("x", 129)), model.ErrInvalid)
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "longaddress@example.com", "LONGADDRESS@example.com"), model.ErrInvalid)
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "a@example.com", "\xff\xfe"+strings.Repeat("x", 12)), model.ErrInvalid)
}

func TestSignUpDoesNotRevealAccounts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	_, _ = f.signup(t, "taken@example.com")
	before := len(f.mail.all())
	require.NoError(t, f.svc.SignUp(ctx, f.c, "taken@example.com", "another password!"), "same answer for a taken address")
	notice := f.mail.last(t, "taken@example.com")
	assert.Len(t, f.mail.all(), before+1)
	assert.Contains(t, notice.Subject, "Sign-up attempt")
	assert.NotContains(t, notice.Text, "#token=")

	// An unverified account gets a link to choose its password instead.
	require.NoError(t, f.svc.SignUp(ctx, f.c, "pending@example.com", pw))
	require.NoError(t, f.svc.SignUp(ctx, f.c, "pending@example.com", pw))
	assert.Contains(t, f.mail.last(t, "pending@example.com").Text, "/reset-password#token=crst_")

	// What follows the insert runs in the background: a failure there is
	// logged, and the answer is still the generic one.
	f.store.set("GetUserByEmail", errBoom)
	before = len(f.mail.all())
	require.NoError(t, f.svc.SignUp(ctx, f.c, "taken@example.com", pw))
	assert.Len(t, f.mail.all(), before)
	assert.Contains(t, f.logs.String(), "identity background step failed")
}

func TestSignUpFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.store.set("CreateUser", errBoom)
	require.ErrorIs(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw), errBoom)
	f.store.set("CreateUser", nil)
	// Failures after the insert are background failures: logged, not
	// answered, and no mail goes out.
	f.store.set("AppendIdentityEvent", errBoom)
	require.NoError(t, f.svc.SignUp(ctx, f.c, "b@example.com", pw))
	f.store.set("AppendIdentityEvent", nil)
	f.store.set("CreateToken", errBoom)
	require.NoError(t, f.svc.SignUp(ctx, f.c, "c@example.com", pw))
	f.store.set("CreateToken", nil)
	assert.Empty(t, f.mail.all())
	assert.Contains(t, f.logs.String(), "identity background step failed")

	svc := f.with(t, func(d *Deps) { d.IDs = failIDs{} })
	require.ErrorIs(t, svc.SignUp(ctx, f.c, "d@example.com", pw), errBoom)

	svc = f.with(t, func(d *Deps) { d.Limiter = failLimiter{} })
	err := svc.SignUp(ctx, f.c, "e@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnavailable, "the limiter fails closed")
}

func TestSignUpRateLimitPerIP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	for i := range limitSignupIP.Limit {
		require.NoError(t, f.svc.SignUp(ctx, f.c, "u"+string(rune('a'+i))+"@example.com", pw))
	}
	err := f.svc.SignUp(ctx, f.c, "late@example.com", pw)
	requireReason(t, err, reason.RateLimited)
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.NotEmpty(t, rej.Metadata["retry_after"])
	require.NoError(t, f.svc.SignUp(ctx, Client{IP: "198.51.100.7"}, "late@example.com", pw), "another address is not limited")
}

func TestResendVerification(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "nobody@example.com"), "unknown address: same answer")
	assert.Empty(t, f.mail.all())
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"))
	assert.Len(t, f.mail.all(), 2)
	_, _ = f.signup(t, "v@example.com")
	n := len(f.mail.all())
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "v@example.com"))
	assert.Len(t, f.mail.all(), n, "verified: nothing sent")
	require.ErrorIs(t, f.svc.ResendVerification(ctx, f.c, "bad"), model.ErrInvalid)
	f.store.set("GetUserByEmail", errBoom)
	require.ErrorIs(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"), errBoom)
	svc := f.with(t, func(d *Deps) { d.Limiter = failLimiter{} })
	require.ErrorIs(t, svc.ResendVerification(ctx, f.c, "a@example.com"), model.ErrUnavailable)
}

func TestVerifyEmailFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	tok := tokenIn(t, f.mail.last(t, "a@example.com"))
	f.store.set("ConsumeToken", errBoom)
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), errBoom)
	f.store.set("ConsumeToken", nil)
	f.store.set("MarkEmailVerified", errBoom)
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), errBoom)

	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"))
	tok = tokenIn(t, f.mail.last(t, "a@example.com"))
	f.store.set("MarkEmailVerified", nil)
	f.clk.Advance(25 * time.Hour)
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), model.ErrUnauthenticated, "expired")
}

func TestMailFailuresAreSwallowed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.mail.err = errBoom
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw), "the answer does not depend on mail delivery")
	f.mail.err = nil
	for range limitMailAccount.Limit + 2 {
		require.NoError(t, f.svc.ResendVerification(ctx, Client{IP: "203.0.113.9"}, "a@example.com"))
	}
	assert.Len(t, f.mail.all(), limitMailAccount.Limit-1, "per-address mail limit (one unit went to the failed send)")
}

func TestLoginGenericFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	_, u := f.signup(t, "a@example.com")
	for name, in := range map[string][2]string{
		"wrong password": {"a@example.com", "wrong password here"},
		"unknown":        {"nobody@example.com", pw},
		"malformed":      {"not an address", pw},
		"too long":       {"a@example.com", strings.Repeat("p", 500)},
	} {
		_, err := f.svc.Login(ctx, Client{IP: name}, in[0], in[1])
		require.ErrorIs(t, err, model.ErrUnauthenticated, name)
		assert.Equal(t, model.ErrUnauthenticated.Error(), err.Error(), "%s: one generic error", name)
	}
	page, err := f.store.ListIdentityEvents(ctx, u.ID, model.PageRequest{})
	require.NoError(t, err)
	var failed int
	for _, e := range page.Items {
		if e.Action == "identity.login" && e.Result == string(reason.Unauthenticated) {
			failed++
		}
	}
	assert.Equal(t, 1, failed, "the failure against the account is audited")

	f.store.set("GetUserByEmail", errBoom)
	_, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
}

func TestLoginWithoutPasswordHash(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	u, err := f.deps.IDs.NewUUID()
	require.NoError(t, err)
	require.NoError(t, f.store.CreateUser(ctx, model.User{ID: model.NewUserID(u), Email: "nopw@example.com", CreatedAt: epoch}))
	_, err = f.svc.Login(ctx, f.c, "nopw@example.com", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestLoginLockoutPerAccount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	_, _ = f.signup(t, "a@example.com") // one login used
	for i := range limitLoginAccount.Limit - 1 {
		_, err := f.svc.Login(ctx, Client{IP: "10.0.0." + string(rune('1'+i%9))}, "a@example.com", "wrong password here")
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	_, err := f.svc.Login(ctx, Client{IP: "10.9.9.9"}, "A@example.com", pw)
	requireReason(t, err, reason.RateLimited)
	_, err = f.svc.Login(ctx, Client{IP: "10.9.9.9"}, "unknown@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "other accounts are not locked")

	f.clk.Advance(limitLoginAccount.Window)
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err, "the lockout ends with the window")
	require.NotNil(t, res.Session)
}

func TestLoginLimitPerIP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	for i := range limitLoginIP.Limit {
		_, err := f.svc.Login(ctx, f.c, "u"+strings.Repeat("x", i)+"@example.com", pw)
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	_, err := f.svc.Login(ctx, f.c, "z@example.com", pw)
	requireReason(t, err, reason.RateLimited)
}

func TestLoginFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	_, _ = f.signup(t, "a@example.com")
	f.store.set("CreateSession", errBoom)
	_, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
	f.store.set("CreateSession", nil)
	f.store.set("AppendIdentityEvent", errBoom)
	_, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
	f.store.set("AppendIdentityEvent", nil)
	svc := f.with(t, func(d *Deps) { d.Limiter = failLimiter{} })
	_, err = svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestSessionLifetimes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")

	// Use within the idle window keeps the session alive...
	for range 15 {
		f.clk.Advance(11 * time.Hour)
		_, err := f.svc.Authenticate(ctx, tok)
		require.NoError(t, err)
	}
	// ...but never past the absolute expiry.
	f.clk.Advance(11 * time.Hour)
	_, err := f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "absolute timeout")

	tok, _ = f.signup(t, "b@example.com")
	f.clk.Advance(12 * time.Hour)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "idle timeout")

	_, err = f.svc.Authenticate(ctx, "cses_garbage")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	other, _, err := NewToken(KindSession, rand.Reader)
	require.NoError(t, err)
	_, err = f.svc.Authenticate(ctx, other)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestAuthenticateFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	f.store.set("GetSessionByTokenHash", errBoom)
	_, err := f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, errBoom)
	f.store.set("GetSessionByTokenHash", nil)
	f.store.set("GetUser", errBoom)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, errBoom)
	f.store.set("GetUser", model.ErrNotFound)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	f.store.set("GetUser", nil)
	f.clk.Advance(time.Hour)
	f.store.set("TouchSession", errBoom)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, errBoom)
	f.store.set("TouchSession", model.ErrNotFound)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestLoginAlwaysIssuesANewSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	first, _ := f.signup(t, "a@example.com")
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	assert.NotEqual(t, first, res.Session.Token, "session fixation: login never reuses a token")
}

func TestLogoutAndSessions(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "a@example.com")
	res, err := f.svc.Login(ctx, Client{IP: "198.51.100.1", UserAgent: strings.Repeat("u", 1000)}, "a@example.com", pw)
	require.NoError(t, err)
	tok2 := res.Session.Token
	assert.Len(t, res.Session.Session.UserAgent, maxUserAgent)

	cur, list, err := f.svc.ListSessions(ctx, tok)
	require.NoError(t, err)
	assert.Equal(t, u.ID, cur.User.ID)
	require.Len(t, list, 2)
	for _, s := range list {
		assert.Nil(t, s.TokenHash, "hashes are not returned")
	}
	require.NoError(t, f.svc.RevokeSession(ctx, f.c, tok, res.Session.Session.ID))
	_, err = f.svc.Authenticate(ctx, tok2)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	require.NoError(t, f.svc.Logout(ctx, f.c, tok))
	require.NoError(t, f.svc.Logout(ctx, f.c, tok), "twice is fine")
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, _, err = f.svc.ListSessions(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	require.ErrorIs(t, f.svc.RevokeSession(ctx, f.c, tok, res.Session.Session.ID), model.ErrUnauthenticated)
}

func TestSessionIsolation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	a, _ := f.signup(t, "a@example.com")
	b, _ := f.signup(t, "b@example.com")
	cur, err := f.svc.Authenticate(ctx, b)
	require.NoError(t, err)
	require.ErrorIs(t, f.svc.RevokeSession(ctx, f.c, a, cur.Session.ID), model.ErrNotFound, "A cannot revoke B's session")
	_, err = f.svc.Authenticate(ctx, b)
	require.NoError(t, err)
}

func TestSessionStoreFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	f.store.set("ListSessions", errBoom)
	_, _, err := f.svc.ListSessions(ctx, tok)
	require.ErrorIs(t, err, errBoom)
	f.store.set("RevokeSession", errBoom)
	require.ErrorIs(t, f.svc.Logout(ctx, f.c, tok), errBoom)
	require.ErrorIs(t, f.svc.RevokeSession(ctx, f.c, tok, "ses_x"), errBoom)
	f.store.set("RevokeSession", nil)
	f.store.set("GetSessionByTokenHash", errBoom)
	require.ErrorIs(t, f.svc.Logout(ctx, f.c, tok), errBoom)
	f.store.set("GetSessionByTokenHash", nil)
	svc := f.with(t, func(d *Deps) { d.Rand = emptyRandAfter() })
	_, err = svc.Login(ctx, f.c, "a@example.com", pw)
	require.Error(t, err, "no randomness for the session token")
	svc = f.with(t, func(d *Deps) { d.IDs = failIDs{} })
	_, err = svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
}

// emptyRandAfter yields the 32 bytes New needs, then fails.
func emptyRandAfter() *limitedRand { return &limitedRand{n: 32} }

type limitedRand struct {
	mu sync.Mutex
	n  int
}

func (r *limitedRand) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n < len(p) {
		return 0, errBoom
	}
	r.n -= len(p)
	return rand.Read(p)
}

func TestChangePassword(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	other, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)

	_, err = f.svc.ChangePassword(ctx, f.c, tok, "wrong password here", "a brand new password")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.ChangePassword(ctx, f.c, tok, pw, "short")
	require.ErrorIs(t, err, model.ErrInvalid)

	ns, err := f.svc.ChangePassword(ctx, f.c, tok, pw, "a brand new password")
	require.NoError(t, err)
	for _, old := range []string{tok, other.Session.Token} {
		_, err = f.svc.Authenticate(ctx, old)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "every old session ends")
	}
	_, err = f.svc.Authenticate(ctx, ns.Token)
	require.NoError(t, err)
	assert.Contains(t, f.mail.last(t, "a@example.com").Subject, "password was changed")
	assert.NotContains(t, f.mail.last(t, "a@example.com").Text, "a brand new password")
	_, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.Login(ctx, f.c, "a@example.com", "a brand new password")
	require.NoError(t, err)

	_, err = f.svc.ChangePassword(ctx, f.c, "bad", pw, "x")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	f.store.set("ChangePassword", errBoom)
	_, err = f.svc.ChangePassword(ctx, f.c, ns.Token, "a brand new password", "yet another password")
	require.ErrorIs(t, err, errBoom)
	f.store.set("ChangePassword", nil)
	f.store.set("CreateSession", errBoom)
	_, err = f.svc.ChangePassword(ctx, f.c, ns.Token, "a brand new password", "yet another password")
	require.ErrorIs(t, err, errBoom)
}

func TestReauthLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	for range limitPassword.Limit {
		_, err := f.svc.ChangePassword(ctx, f.c, tok, "wrong password here", "a brand new password")
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	_, err := f.svc.ChangePassword(ctx, f.c, tok, pw, "a brand new password")
	requireReason(t, err, reason.RateLimited)
}

func TestPasswordReset(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	old, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)

	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "nobody@example.com"), "same answer for unknown")
	n := len(f.mail.all())
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "A@example.com"))
	require.Len(t, f.mail.all(), n+1)
	m := f.mail.last(t, "a@example.com")
	assert.Contains(t, m.Text, "/reset-password#token=crst_")
	tok := tokenIn(t, m)

	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "short"), model.ErrInvalid)
	require.NoError(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "a brand new password"))
	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "another new password"), model.ErrUnauthenticated, "single use")
	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, "nope", "another new password"), model.ErrUnauthenticated)
	_, err = f.svc.Authenticate(ctx, old.Session.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "reset ends every session")
	u, err := f.store.GetUserByEmail(ctx, "a@example.com")
	require.NoError(t, err)
	assert.True(t, u.EmailVerified(), "the reset link proved the mailbox")

	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"))
	tok = tokenIn(t, f.mail.last(t, "a@example.com"))
	f.clk.Advance(31 * time.Minute)
	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "another new password"), model.ErrUnauthenticated, "expired")
	require.ErrorIs(t, f.svc.RequestPasswordReset(ctx, f.c, "bad"), model.ErrInvalid)
}

func TestPasswordResetFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"))
	tok := tokenIn(t, f.mail.last(t, "a@example.com"))
	for _, method := range []string{"GetToken", "GetUser", "ConsumeToken", "ChangePassword", "MarkEmailVerified"} {
		f.store.set(method, errBoom)
		require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "a brand new password"), errBoom, method)
		f.store.set(method, nil)
		if method == "ChangePassword" || method == "MarkEmailVerified" {
			require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"))
			tok = tokenIn(t, f.mail.last(t, "a@example.com"))
		}
	}
	f.store.set("ConsumeToken", model.ErrNotFound)
	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "a brand new password"), model.ErrUnauthenticated, "lost a race")
	f.store.set("ConsumeToken", nil)

	f.store.set("GetUserByEmail", errBoom)
	require.ErrorIs(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"), errBoom)
	f.store.set("GetUserByEmail", nil)
	f.store.set("CreateToken", errBoom)
	before := len(f.mail.all())
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"), "a background failure is not answered")
	assert.Len(t, f.mail.all(), before)
	f.store.set("CreateToken", nil)
	svc := f.with(t, func(d *Deps) { d.Limiter = failLimiter{} })
	require.ErrorIs(t, svc.RequestPasswordReset(ctx, f.c, "a@example.com"), model.ErrUnavailable)

	for range limitResetIP.Limit {
		_ = f.svc.RequestPasswordReset(ctx, Client{IP: "203.0.113.50"}, "x@example.com")
	}
	requireReason(t, f.svc.RequestPasswordReset(ctx, Client{IP: "203.0.113.50"}, "x@example.com"), reason.RateLimited)
}

func TestTOTPFlow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "a@example.com")

	_, err := f.svc.EnrollTOTP(ctx, f.c, tok, "wrong password here")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "enrollment needs the password")
	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, tok, "000000")
	requireReason(t, err, reason.InvalidArgument)

	en, err := f.svc.EnrollTOTP(ctx, f.c, tok, pw)
	require.NoError(t, err)
	assert.Contains(t, en.URI, "otpauth://totp/Concord:a@example.com")
	secret, err := totpEncoding.DecodeString(en.Secret)
	require.NoError(t, err)
	stored, err := f.store.GetUser(ctx, u.ID)
	require.NoError(t, err)
	assert.NotContains(t, string(stored.TOTPSealed), string(secret), "the secret is sealed at rest")

	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, tok, "000000")
	require.ErrorIs(t, err, model.ErrInvalid)
	codes, ns, err := f.svc.ConfirmTOTP(ctx, f.c, tok, totpCode(secret, totpStep(f.clk.Now())))
	require.NoError(t, err)
	require.Len(t, codes, RecoveryCodeCount)
	_, err = f.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "enabling 2FA rotates the session")
	cur, err := f.svc.Authenticate(ctx, ns.Token)
	require.NoError(t, err)
	assert.False(t, cur.Session.MFAAt.IsZero())
	left, err := f.svc.RecoveryCodesLeft(ctx, ns.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount, left)
	_, err = f.svc.EnrollTOTP(ctx, f.c, ns.Token, pw)
	requireReason(t, err, reason.AlreadyExists)

	// Login now needs the second step.
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	require.Nil(t, res.Session)
	require.True(t, strings.HasPrefix(res.MFAToken, string(KindMFALogin)))

	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, "000000", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	// The code used to confirm cannot be replayed within its window.
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, totpCode(secret, totpStep(f.clk.Now())), "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "replay")
	f.clk.Advance(30 * time.Second)
	code := totpCode(secret, totpStep(f.clk.Now()))
	s1, err := f.svc.LoginMFA(ctx, f.c, res.MFAToken, code, "")
	require.NoError(t, err)
	assert.False(t, s1.Session.MFAAt.IsZero())
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, code, "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the login token is single use")

	// Recovery code path (in a fresh second-factor window).
	f.clk.Advance(limitMFA.Window)
	res, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, "", "not-a-code")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, "", "00000-00000")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, "", strings.ToUpper(codes[0]))
	require.NoError(t, err)
	left, err = f.svc.RecoveryCodesLeft(ctx, s1.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount-1, left)

	// The second step expires.
	res, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	f.clk.Advance(6 * time.Minute)
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, "", codes[1])
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.LoginMFA(ctx, f.c, "garbage", "", codes[1])
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	// Disable needs the password and a factor, and rotates.
	_, err = f.svc.DisableTOTP(ctx, f.c, s1.Token, "wrong password here", "", codes[1])
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	off, err := f.svc.DisableTOTP(ctx, f.c, s1.Token, pw, "", codes[1])
	require.NoError(t, err)
	_, err = f.svc.Authenticate(ctx, s1.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.DisableTOTP(ctx, f.c, off.Token, pw, "", codes[2])
	requireReason(t, err, reason.InvalidArgument)
	res, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	require.NotNil(t, res.Session, "one step again")
}

func TestMFALimitPerUser(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	secret, _ := f.enableTOTP(t, tok)
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	for range limitMFA.Limit - 1 { // one unit went to ConfirmTOTP
		_, err := f.svc.LoginMFA(ctx, f.c, res.MFAToken, "000000", "")
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	f.clk.Advance(30 * time.Second)
	_, err = f.svc.LoginMFA(ctx, f.c, res.MFAToken, totpCode(secret, totpStep(f.clk.Now())), "")
	requireReason(t, err, reason.RateLimited)
}

func TestTOTPFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")

	_, err := f.svc.EnrollTOTP(ctx, f.c, "bad", pw)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, "bad", "000000")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.DisableTOTP(ctx, f.c, "bad", pw, "", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.RecoveryCodesLeft(ctx, "bad")
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	f.store.set("PutPendingTOTP", errBoom)
	_, err = f.svc.EnrollTOTP(ctx, f.c, tok, pw)
	require.ErrorIs(t, err, errBoom)
	f.store.set("PutPendingTOTP", nil)
	_, err = f.with(t, func(d *Deps) { d.Keys = failKeys{} }).EnrollTOTP(ctx, f.c, tok, pw)
	require.ErrorIs(t, err, errBoom)
	_, err = f.with(t, func(d *Deps) { d.Rand = emptyRandAfter() }).EnrollTOTP(ctx, f.c, tok, pw)
	require.ErrorIs(t, err, errBoom)

	en, err := f.svc.EnrollTOTP(ctx, f.c, tok, pw)
	require.NoError(t, err)
	secret, err := totpEncoding.DecodeString(en.Secret)
	require.NoError(t, err)
	code := totpCode(secret, totpStep(f.clk.Now()))
	_, _, err = f.with(t, func(d *Deps) { d.Keys = failKeys{} }).ConfirmTOTP(ctx, f.c, tok, code)
	require.ErrorIs(t, err, errBoom)
	_, _, err = f.with(t, func(d *Deps) { d.Rand = emptyRandAfter() }).ConfirmTOTP(ctx, f.c, tok, code)
	require.ErrorIs(t, err, errBoom)
	_, _, err = f.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).ConfirmTOTP(ctx, f.c, tok, code)
	require.ErrorIs(t, err, model.ErrUnavailable)
	f.store.set("EnableTOTP", errBoom)
	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, tok, code)
	require.ErrorIs(t, err, errBoom)
	f.store.set("EnableTOTP", nil)
	f.store.set("RevokeUserSessions", errBoom)
	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, tok, code)
	require.ErrorIs(t, err, errBoom)
	f.store.set("RevokeUserSessions", nil)
	f.store.set("CountRecoveryCodes", errBoom)
	_, err = f.svc.RecoveryCodesLeft(ctx, tok)
	require.ErrorIs(t, err, errBoom)
	f.store.set("CountRecoveryCodes", nil)

	_, err = f.with(t, func(d *Deps) { d.Limiter = failLimiter{} }).DisableTOTP(ctx, f.c, tok, pw, code, "")
	require.ErrorIs(t, err, model.ErrUnavailable)
	f.clk.Advance(30 * time.Second)
	code = totpCode(secret, totpStep(f.clk.Now()))
	f.store.set("DisableTOTP", errBoom)
	_, err = f.svc.DisableTOTP(ctx, f.c, tok, pw, code, "")
	require.ErrorIs(t, err, errBoom)
	f.store.set("DisableTOTP", nil)
	f.clk.Advance(limitMFA.Window)
	code = totpCode(secret, totpStep(f.clk.Now()))
	f.store.set("RevokeUserSessions", errBoom)
	_, err = f.svc.DisableTOTP(ctx, f.c, tok, pw, code, "")
	require.ErrorIs(t, err, errBoom)
}

func TestSecondFactorFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, u := f.signup(t, "a@example.com")
	secret, codes := f.enableTOTP(t, tok)
	// fresh starts a login in a new limiter window and returns its token
	// and a current, unused code.
	fresh := func() (string, string) {
		f.clk.Advance(limitMFA.Window)
		res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
		require.NoError(t, err)
		return res.MFAToken, totpCode(secret, totpStep(f.clk.Now()))
	}
	for _, method := range []string{"GetToken", "GetUser", "AdvanceTOTPStep", "ConsumeToken", "CreateSession"} {
		mfa, code := fresh()
		f.store.set(method, errBoom)
		_, err := f.svc.LoginMFA(ctx, f.c, mfa, code, "")
		require.ErrorIs(t, err, errBoom, method)
		f.store.set(method, nil)
	}
	mfa, code := fresh()
	f.store.set("ConsumeToken", model.ErrNotFound)
	_, err := f.svc.LoginMFA(ctx, f.c, mfa, code, "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "lost the race for the login token")
	f.store.set("ConsumeToken", nil)

	mfa, _ = fresh()
	f.store.set("UseRecoveryCode", errBoom)
	_, err = f.svc.LoginMFA(ctx, f.c, mfa, "", codes[0])
	require.ErrorIs(t, err, errBoom)
	f.store.set("UseRecoveryCode", nil)

	mfa, code = fresh()
	_, err = f.with(t, func(d *Deps) { d.Keys = failKeys{} }).LoginMFA(ctx, f.c, mfa, code, "")
	require.ErrorIs(t, err, errBoom)

	mfa, code = fresh()
	f.store.set("AdvanceTOTPStep", model.ErrConflict)
	_, err = f.svc.LoginMFA(ctx, f.c, mfa, code, "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a concurrent use of the same step")
	f.store.set("AdvanceTOTPStep", nil)

	require.NoError(t, f.store.DisableTOTP(ctx, u.ID))
	_, err = f.svc.LoginMFA(ctx, f.c, mfa, code, "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "factor removed in between")
	_, err = f.with(t, func(d *Deps) { d.Rand = emptyRandAfter() }).Login(ctx, f.c, "a@example.com", pw)
	require.Error(t, err)
}

func TestMFATokenIssueFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	_, _ = f.enableTOTP(t, tok)
	f.store.set("CreateToken", errBoom)
	_, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
	f.store.set("CreateToken", nil)
	f.store.set("AppendIdentityEvent", errBoom)
	_, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.ErrorIs(t, err, errBoom)
}

func TestConcurrentLoginMFAIsSingleUse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	tok, _ := f.signup(t, "a@example.com")
	_, codes := f.enableTOTP(t, tok)
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := range 4 {
		wg.Go(func() {
			if _, err := f.svc.LoginMFA(ctx, f.c, res.MFAToken, "", codes[i]); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, 1, ok, "one second step per login")
}

func TestAuditFailuresOnFailurePathsAreLogged(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.store.set("AppendIdentityEvent", errBoom)
	_, err := f.svc.Login(t.Context(), f.c, "nobody@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the generic answer survives an audit failure")
	_, err = f.with(t, func(d *Deps) { d.IDs = failIDs{} }).Login(t.Context(), f.c, "nobody@example.com", pw)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	assert.NotErrorIs(t, err, errBoom)
}
