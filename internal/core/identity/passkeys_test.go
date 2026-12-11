package identity

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/identity/passkeytest"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const (
	consoleOrigin = "https://console.example.test"
	consoleRPID   = "console.example.test"
)

func newAuthenticator(t *testing.T) *passkeytest.Authenticator {
	t.Helper()
	return passkeytest.New(t, consoleOrigin, consoleRPID)
}

// addPasskey runs the registration ceremony for the session of tok.
func (f *fixture) addPasskey(t *testing.T, tok string, auth *passkeytest.Authenticator, name string) PasskeyAdded {
	t.Helper()
	ctx := t.Context()
	begin, err := f.svc.BeginPasskeyRegistration(ctx, f.c, tok, testPassword)
	require.NoError(t, err)
	added, err := f.svc.FinishPasskeyRegistration(ctx, f.c, tok, begin.ChallengeToken, name, auth.Create(begin.OptionsJSON))
	require.NoError(t, err)
	return added
}

// passkeyUser signs up a verified user with one passkey; it returns the
// session token that registration issued.
func (f *fixture) passkeyUser(t *testing.T, email string) (string, model.User, *passkeytest.Authenticator, PasskeyAdded) {
	t.Helper()
	tok, user := f.signup(t, email)
	auth := newAuthenticator(t)
	added := f.addPasskey(t, tok, auth, "Laptop")
	return added.Session.Token, user, auth, added
}

// auditOf returns the identity events of user, newest first, as
// "action result".
func (f *fixture) auditOf(t *testing.T, user model.UserID) []string {
	t.Helper()
	page, err := f.store.ListIdentityEvents(t.Context(), user, model.PageRequest{})
	require.NoError(t, err)
	out := make([]string, 0, len(page.Items))
	for i := range page.Items {
		out = append(out, page.Items[i].Action+" "+page.Items[i].Result)
	}
	return out
}

// loginWithPasskey runs a usernameless sign-in with auth.
func (f *fixture) loginWithPasskey(t *testing.T, auth *passkeytest.Authenticator) (NewSession, error) {
	t.Helper()
	ctx := t.Context()
	begin, err := f.svc.BeginPasskeyLogin(ctx, f.c, "")
	if err != nil {
		return NewSession{}, err
	}
	return f.svc.FinishPasskeyLogin(ctx, f.c, begin.ChallengeToken, "", auth.Get(begin.OptionsJSON))
}

func TestPasskeyRegistration(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, user := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)

	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(begin.ChallengeToken, "cpkc_"))
	opts := passkeytest.DecodeOptions[passkeytest.CreationOptions](t, begin.OptionsJSON)
	assert.Equal(t, "required", opts.PublicKey.AuthenticatorSelection.UserVerification, "user verification is required")
	assert.Equal(t, "required", opts.PublicKey.AuthenticatorSelection.ResidentKey, "credentials are discoverable")
	handle, err := base64.RawURLEncoding.DecodeString(opts.PublicKey.User.ID)
	require.NoError(t, err)
	assert.Len(t, handle, 16, "the user handle is the random user UUID, not the address")
	assert.NotContains(t, string(handle), "example.com")

	added, err := fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "  Work laptop ", auth.Create(begin.OptionsJSON))
	require.NoError(t, err)
	assert.Equal(t, "Work laptop", added.Passkey.Name)
	assert.Equal(t, auth.CredentialID, added.Passkey.CredentialID)

	_, err = fixture.svc.Authenticate(ctx, tok)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "adding a passkey rotates the session")
	cur, err := fixture.svc.Authenticate(ctx, added.Session.Token)
	require.NoError(t, err)
	assert.False(t, cur.Session.MFAAt.IsZero(), "the authenticator just verified the user")
	assert.True(t, cur.User.PasskeyEnabled)
	assert.True(t, cur.User.MFAEnabled())
	assert.False(t, cur.User.TOTPEnabled())

	list, err := fixture.svc.ListPasskeys(ctx, added.Session.Token)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "Work laptop", list[0].Name)
	assert.Empty(t, list[0].PublicKey, "key material is not listed")
	assert.Empty(t, list[0].CredentialID)
	assert.Contains(t, fixture.auditOf(t, user.ID), "identity.passkey_add OK")
}

func TestPasskeyRegistrationNeedsPasswordAndVerifiedAddress(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, user := fixture.signup(t, "a@example.com")

	_, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, "not the password")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	assert.Contains(t, fixture.auditOf(t, user.ID), "identity.passkey_add UNAUTHENTICATED")
	_, err = fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, "cses_bad", testPassword)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "new@example.com", testPassword))
	res, err := fixture.svc.Login(ctx, fixture.c, "new@example.com", testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, res.Session.Token, testPassword)
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestPasskeyRegistrationRefusals(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(a *passkeytest.Authenticator)
	}{
		"without user verification": {func(a *passkeytest.Authenticator) { a.UserVerified = false }},
		"without user presence":     {func(a *passkeytest.Authenticator) { a.UserPresent = false }},
		"from another origin":       {func(a *passkeytest.Authenticator) { a.Origin = "https://console.example.test.evil.test" }},
		"for another relying party": {func(a *passkeytest.Authenticator) { a.RelyingParty = "evil.test" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newFixture(t)
			ctx := t.Context()
			tok, user := fixture.signup(t, "a@example.com")
			auth := newAuthenticator(t)
			tc.change(auth)
			begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "x", auth.Create(begin.OptionsJSON))
			require.ErrorIs(t, err, model.ErrInvalid)
			list, err := fixture.svc.ListPasskeys(ctx, tok)
			require.NoError(t, err)
			assert.Empty(t, list)
			assert.Contains(t, fixture.auditOf(t, user.ID), "identity.passkey_add INVALID_ARGUMENT")
			_, err = fixture.svc.Authenticate(ctx, tok)
			require.NoError(t, err, "a refused registration keeps the session")
		})
	}
}

func TestPasskeyRegistrationRejectsBadInput(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)
	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	answer := auth.Create(begin.OptionsJSON)

	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, strings.Repeat("n", 101), answer)
	require.ErrorIs(t, err, model.ErrInvalid, "name too long")
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, "garbage", "x", answer)
	require.ErrorIs(t, err, model.ErrInvalid, "malformed challenge token")
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, "cses_bad", begin.ChallengeToken, "x", answer)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	added, err := fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "", answer)
	require.NoError(t, err, "input refused before the ceremony does not spend the challenge")
	assert.Equal(t, defaultPasskeyName, added.Passkey.Name, "an empty name takes the default")

	// A malformed answer does spend it: a challenge gets one try.
	begin, err = fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, added.Session.Token, testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, added.Session.Token, begin.ChallengeToken, "x", []byte("not json"))
	require.ErrorIs(t, err, model.ErrInvalid, "malformed credential")
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, added.Session.Token, begin.ChallengeToken, "x", auth.Create(begin.OptionsJSON))
	require.ErrorIs(t, err, model.ErrInvalid, "the challenge had its one try")
}

func TestPasskeyChallengeIsSingleUse(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)
	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	answer := auth.Create(begin.OptionsJSON)
	added, err := fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "x", answer)
	require.NoError(t, err)

	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, added.Session.Token, begin.ChallengeToken, "x", answer)
	require.ErrorIs(t, err, model.ErrInvalid, "a replayed registration is refused")
	list, err := fixture.svc.ListPasskeys(ctx, added.Session.Token)
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

func TestPasskeyChallengeExpires(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)
	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	answer := auth.Create(begin.OptionsJSON)

	fixture.clk.Advance(5 * time.Minute)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "x", answer)
	require.ErrorIs(t, err, model.ErrInvalid, "a challenge ends at its TTL")
}

func TestPasskeyRegistrationChallengeOfAnotherUser(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tokA, userA := fixture.signup(t, "a@example.com")
	tokB, _ := fixture.signup(t, "b@example.com")
	auth := newAuthenticator(t)

	beginB, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tokB, testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tokA, beginB.ChallengeToken, "x", auth.Create(beginB.OptionsJSON))
	require.ErrorIs(t, err, model.ErrInvalid, "A cannot finish B's ceremony")
	listA, err := fixture.svc.ListPasskeys(ctx, tokA)
	require.NoError(t, err)
	assert.Empty(t, listA)
	assert.Contains(t, fixture.auditOf(t, userA.ID), "identity.passkey_add INVALID_ARGUMENT")

	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tokB, beginB.ChallengeToken, "x", auth.Create(beginB.OptionsJSON))
	require.ErrorIs(t, err, model.ErrInvalid, "the foreign attempt spent the challenge")
}

func TestPasskeyChallengePurposeIsBound(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)
	login, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, login.ChallengeToken, "x", auth.Create(login.OptionsJSON))
	require.ErrorIs(t, err, model.ErrInvalid, "a sign-in challenge cannot register a passkey")
}

func TestPasskeyRegistrationLimitsAndDuplicates(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _, auth, _ := fixture.passkeyUser(t, "a@example.com")
	cur, err := fixture.svc.Authenticate(ctx, tok)
	require.NoError(t, err)
	_ = cur

	// The same authenticator again: the library asks it to exclude known
	// credentials, and a virtual one that ignores that is refused by the
	// store.
	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	opts := passkeytest.DecodeOptions[passkeytest.CreationOptions](t, begin.OptionsJSON)
	require.Len(t, opts.PublicKey.ExcludeCredentials, 1, "registered credentials are excluded")
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "again", auth.Create(begin.OptionsJSON))
	requireReason(t, err, reason.AlreadyExists)

	for i := 1; i < model.MaxPasskeysPerUser; i++ {
		fixture.clk.Advance(16 * time.Minute) // per-user limits are per 15 minutes
		tok = fixture.addPasskey(t, tok, newAuthenticator(t), "key").Session.Token
	}
	fixture.clk.Advance(16 * time.Minute)
	_, err = fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	requireReason(t, err, reason.QuotaExceeded)
}

func TestPasskeyLogin(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, user, auth, added := fixture.passkeyUser(t, "a@example.com")

	begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err)
	opts := passkeytest.DecodeOptions[passkeytest.RequestOptions](t, begin.OptionsJSON)
	assert.Equal(t, "required", opts.PublicKey.UserVerification)
	assert.Empty(t, opts.PublicKey.AllowCredentials, "a usernameless sign-in names no account")

	fixture.clk.Advance(time.Minute)
	session, err := fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", auth.Get(begin.OptionsJSON))
	require.NoError(t, err)
	cur, err := fixture.svc.Authenticate(ctx, session.Token)
	require.NoError(t, err)
	assert.Equal(t, user.ID, cur.User.ID)
	assert.False(t, cur.Session.MFAAt.IsZero(), "a passkey sign-in is a multi-factor session")
	assert.Contains(t, fixture.auditOf(t, user.ID), "identity.passkey_use OK")

	list, err := fixture.svc.ListPasskeys(ctx, session.Token)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, added.Passkey.ID, list[0].ID)
	assert.Equal(t, uint32(1), list[0].SignCount)
	assert.True(t, list[0].LastUsedAt.Equal(fixture.clk.Now()))
}

// newPasskeyFixture is a fixture with one user whose passkey is auth.
func newPasskeyFixture(t *testing.T) (*fixture, *passkeytest.Authenticator) {
	t.Helper()
	fixture := newFixture(t)
	_, _, auth, _ := fixture.passkeyUser(t, "a@example.com")
	return fixture, auth
}

func TestPasskeyLoginRefusals(t *testing.T) {
	t.Parallel()
	// Every case runs on its own fixture: a failed sign-in must not depend
	// on what an earlier one did.
	cases := map[string]func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error{
		"replayed assertion": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			answer := auth.Get(begin.OptionsJSON)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", answer)
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", answer)
			return err
		},
		"expired challenge": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			answer := auth.Get(begin.OptionsJSON)
			fixture.clk.Advance(5 * time.Minute)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", answer)
			return err
		},
		"answer to another challenge": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			first, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			second, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, first.ChallengeToken, "", auth.Get(second.OptionsJSON))
			return err
		},
		"another origin": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			phisher := *auth
			phisher.Origin = "https://console-example.test"
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", phisher.Get(begin.OptionsJSON))
			return err
		},
		"without user verification": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			weak := *auth
			weak.UserVerified = false
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", weak.Get(begin.OptionsJSON))
			return err
		},
		"unknown credential": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			stranger := newAuthenticator(t)
			stranger.UserHandle = auth.UserHandle
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", stranger.Get(begin.OptionsJSON))
			return err
		},
		"another key signs for the credential": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			forger := newAuthenticator(t)
			forger.CredentialID, forger.UserHandle = auth.CredentialID, auth.UserHandle
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", forger.Get(begin.OptionsJSON))
			return err
		},
		"malformed answer": func(t *testing.T, fixture *fixture, _ *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", []byte("{"))
			return err
		},
		"malformed challenge token": func(t *testing.T, fixture *fixture, auth *passkeytest.Authenticator) error {
			t.Helper()
			ctx := t.Context()
			begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
			require.NoError(t, err)
			_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, "cpkc_nope", "", auth.Get(begin.OptionsJSON))
			return err
		},
	}
	for name, attempt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture, auth := newPasskeyFixture(t)
			require.ErrorIs(t, attempt(t, fixture, auth), model.ErrUnauthenticated)
			session, err := fixture.loginWithPasskey(t, auth)
			require.NoError(t, err, "a refused attempt leaves the honest sign-in working")
			assert.NotEmpty(t, session.Token)
		})
	}
}

func TestPasskeyLoginCredentialOfAnotherUser(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, _, authA, _ := fixture.passkeyUser(t, "a@example.com")
	_, userB, authB, _ := fixture.passkeyUser(t, "b@example.com")

	// A signs with A's credential but claims to be B (B's user handle).
	begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err)
	claim := *authA
	claim.UserHandle = authB.UserHandle
	_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", claim.Get(begin.OptionsJSON))
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a credential cannot sign in as another user")
	assert.NotContains(t, fixture.auditOf(t, userB.ID), "identity.passkey_use OK")

	// The honest sign-ins still work and each lands on its own user.
	sessionA, err := fixture.loginWithPasskey(t, authA)
	require.NoError(t, err)
	sessionB, err := fixture.loginWithPasskey(t, authB)
	require.NoError(t, err)
	curA, err := fixture.svc.Authenticate(ctx, sessionA.Token)
	require.NoError(t, err)
	curB, err := fixture.svc.Authenticate(ctx, sessionB.Token)
	require.NoError(t, err)
	assert.NotEqual(t, curA.User.ID, curB.User.ID)
}

func TestPasskeyCounterRegressionFlagsTheCredential(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, user, auth, added := fixture.passkeyUser(t, "a@example.com")
	auth.SignCount = 10
	_, err := fixture.loginWithPasskey(t, auth)
	require.NoError(t, err)

	// A clone of the authenticator, behind the real one.
	auth.SignCount = 4
	_, err = fixture.loginWithPasskey(t, auth)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	events := fixture.auditOf(t, user.ID)
	assert.Contains(t, events, "identity.passkey_clone_suspected OK")
	assert.Contains(t, events, "identity.passkey_use UNAUTHENTICATED")

	// The flagged passkey stays unusable, whatever its counter says.
	auth.SignCount = 50
	_, err = fixture.loginWithPasskey(t, auth)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	list, err := fixture.svc.ListPasskeys(ctx, tok)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.False(t, list[0].Usable())
	assert.Equal(t, uint32(11), list[0].SignCount, "the counter does not move back")

	// The user removes it and registers the authenticator again.
	next, err := fixture.svc.DeletePasskey(ctx, fixture.c, tok, added.Passkey.ID, testPassword)
	require.NoError(t, err)
	fixture.addPasskey(t, next.Token, newAuthenticator(t), "replacement")
}

func TestPasskeyReplayedCounterIsRefused(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, _, auth, _ := fixture.passkeyUser(t, "a@example.com")
	auth.CountUp = false
	auth.SignCount = 7
	_, err := fixture.loginWithPasskey(t, auth)
	require.NoError(t, err)
	_, err = fixture.loginWithPasskey(t, auth)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the same counter twice")
}

func TestPasskeyWithoutCounterKeepsWorking(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, _, auth, _ := fixture.passkeyUser(t, "a@example.com")
	auth.CountUp, auth.SignCount = false, 0
	for range 3 {
		_, err := fixture.loginWithPasskey(t, auth)
		require.NoError(t, err, "authenticators that always report 0 are not clones")
	}
}

func TestPasswordLoginRequiresPasskeyAsSecondFactor(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, user, auth, _ := fixture.passkeyUser(t, "a@example.com")

	res, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	require.Nil(t, res.Session, "a passkey counts as MFA where TOTP does")
	require.NotEmpty(t, res.MFAToken)
	assert.True(t, res.PasskeyAvailable)
	assert.False(t, res.TOTPAvailable)

	_, err = fixture.svc.LoginMFA(ctx, fixture.c, res.MFAToken, "123456", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "no TOTP is set up")

	begin, err := fixture.svc.BeginPasskeyLogin(ctx, fixture.c, res.MFAToken)
	require.NoError(t, err)
	opts := passkeytest.DecodeOptions[passkeytest.RequestOptions](t, begin.OptionsJSON)
	require.Len(t, opts.PublicKey.AllowCredentials, 1, "only the user's own passkeys are offered")
	answer := auth.Get(begin.OptionsJSON)
	session, err := fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, res.MFAToken, answer)
	require.NoError(t, err)
	cur, err := fixture.svc.Authenticate(ctx, session.Token)
	require.NoError(t, err)
	assert.Equal(t, user.ID, cur.User.ID)
	assert.False(t, cur.Session.MFAAt.IsZero())

	_, err = fixture.svc.LoginMFA(ctx, fixture.c, res.MFAToken, "123456", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the second-step token is spent")
	_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, res.MFAToken, answer)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

// secondStepFixture has users A and B with a passkey each, both waiting for
// the second step of a password login.
type secondStepFixture struct {
	*fixture
	authA, authB   *passkeytest.Authenticator
	loginA, loginB LoginResult
}

func newSecondStepFixture(t *testing.T) secondStepFixture {
	t.Helper()
	ctx := t.Context()
	fixture := newFixture(t)
	_, _, authA, _ := fixture.passkeyUser(t, "a@example.com")
	_, _, authB, _ := fixture.passkeyUser(t, "b@example.com")
	loginA, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	loginB, err := fixture.svc.Login(ctx, fixture.c, "b@example.com", testPassword)
	require.NoError(t, err)
	return secondStepFixture{fixture: fixture, authA: authA, authB: authB, loginA: loginA, loginB: loginB}
}

func TestSecondStepPasskeyBoundToItsUser(t *testing.T) {
	t.Parallel()
	t.Run("B's passkey answers A's challenge", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		two := newSecondStepFixture(t)
		begin, err := two.svc.BeginPasskeyLogin(ctx, two.c, two.loginA.MFAToken)
		require.NoError(t, err)
		_, err = two.svc.FinishPasskeyLogin(ctx, two.c, begin.ChallengeToken, two.loginA.MFAToken, two.authB.Get(begin.OptionsJSON))
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
	t.Run("A's challenge finished with B's second-step token", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		two := newSecondStepFixture(t)
		begin, err := two.svc.BeginPasskeyLogin(ctx, two.c, two.loginA.MFAToken)
		require.NoError(t, err)
		_, err = two.svc.FinishPasskeyLogin(ctx, two.c, begin.ChallengeToken, two.loginB.MFAToken, two.authA.Get(begin.OptionsJSON))
		require.ErrorIs(t, err, model.ErrUnauthenticated, "the challenge and the token must name one user")
		_, err = two.svc.LoginMFA(ctx, two.c, two.loginB.MFAToken, "000000", "")
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
	t.Run("a usernameless challenge is not a second step", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		two := newSecondStepFixture(t)
		begin, err := two.svc.BeginPasskeyLogin(ctx, two.c, "")
		require.NoError(t, err)
		_, err = two.svc.FinishPasskeyLogin(ctx, two.c, begin.ChallengeToken, two.loginA.MFAToken, two.authA.Get(begin.OptionsJSON))
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
	t.Run("a second-step challenge is not a sign-in", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		two := newSecondStepFixture(t)
		begin, err := two.svc.BeginPasskeyLogin(ctx, two.c, two.loginA.MFAToken)
		require.NoError(t, err)
		_, err = two.svc.FinishPasskeyLogin(ctx, two.c, begin.ChallengeToken, "", two.authA.Get(begin.OptionsJSON))
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
	t.Run("unusable second-step tokens", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		two := newSecondStepFixture(t)
		_, err := two.svc.BeginPasskeyLogin(ctx, two.c, "cmfa_unknown")
		require.ErrorIs(t, err, model.ErrUnauthenticated)
		_, err = two.svc.BeginPasskeyLogin(ctx, two.c, "cses_"+strings.Repeat("A", 43))
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	})
}

func TestSecondStepWithOnlyAFlaggedPasskey(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, _, auth, _ := fixture.passkeyUser(t, "a@example.com")
	auth.SignCount = 9
	_, err := fixture.loginWithPasskey(t, auth)
	require.NoError(t, err)
	auth.SignCount = 2
	_, err = fixture.loginWithPasskey(t, auth)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	login, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.BeginPasskeyLogin(ctx, fixture.c, login.MFAToken)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "no usable passkey is left to offer")
}

func TestPasskeyAlongsideTOTP(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	secret, _ := fixture.enableTOTP(t, tok)
	res, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	assert.True(t, res.TOTPAvailable)
	assert.False(t, res.PasskeyAvailable)

	fixture.clk.Advance(time.Minute)
	session, err := fixture.svc.LoginMFA(ctx, fixture.c, res.MFAToken, totpCode(secret, totpStep(fixture.clk.Now())), "")
	require.NoError(t, err)
	auth := newAuthenticator(t)
	added := fixture.addPasskey(t, session.Token, auth, "Phone")

	fixture.clk.Advance(time.Minute)
	res, err = fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	assert.True(t, res.TOTPAvailable)
	assert.True(t, res.PasskeyAvailable)
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, added.Session.Token, added.Passkey.ID, testPassword)
	require.NoError(t, err)
	res, err = fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	assert.True(t, res.TOTPAvailable)
	assert.False(t, res.PasskeyAvailable, "TOTP still protects the account")
}

func TestPasskeyRemoval(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tokA, userA, authA, addedA := fixture.passkeyUser(t, "a@example.com")
	tokB, _, _, addedB := fixture.passkeyUser(t, "b@example.com")

	_, err := fixture.svc.DeletePasskey(ctx, fixture.c, tokA, addedA.Passkey.ID, "not the password")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, tokA, addedB.Passkey.ID, testPassword)
	require.ErrorIs(t, err, model.ErrNotFound, "another user's passkey")
	listB, err := fixture.svc.ListPasskeys(ctx, tokB)
	require.NoError(t, err)
	assert.Len(t, listB, 1, "the other user's passkey is untouched")
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, "cses_bad", addedA.Passkey.ID, testPassword)
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	next, err := fixture.svc.DeletePasskey(ctx, fixture.c, tokA, addedA.Passkey.ID, testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.Authenticate(ctx, tokA)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "removing a passkey rotates the session")
	cur, err := fixture.svc.Authenticate(ctx, next.Token)
	require.NoError(t, err)
	assert.False(t, cur.User.PasskeyEnabled)
	assert.True(t, cur.Session.MFAAt.IsZero())
	assert.Contains(t, fixture.auditOf(t, userA.ID), "identity.passkey_remove OK")

	_, err = fixture.loginWithPasskey(t, authA)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a removed passkey signs nobody in")
	res, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	assert.NotNil(t, res.Session, "without a second factor the password is enough again")
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, next.Token, addedA.Passkey.ID, testPassword)
	require.ErrorIs(t, err, model.ErrNotFound)
}

func TestPasskeyStoreFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	auth := newAuthenticator(t)

	for _, method := range []string{"ListPasskeys", "CreatePasskeyChallenge"} {
		fixture.store.set(method, errBoom)
		_, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
		require.ErrorIs(t, err, errBoom, method)
		fixture.store.set(method, nil)
	}
	begin, err := fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	answer := auth.Create(begin.OptionsJSON)
	fixture.store.set("ConsumePasskeyChallenge", errBoom)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "x", answer)
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("ConsumePasskeyChallenge", nil)

	begin, err = fixture.svc.BeginPasskeyRegistration(ctx, fixture.c, tok, testPassword)
	require.NoError(t, err)
	fixture.store.set("CreatePasskey", errBoom)
	_, err = fixture.svc.FinishPasskeyRegistration(ctx, fixture.c, tok, begin.ChallengeToken, "x", auth.Create(begin.OptionsJSON))
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("CreatePasskey", nil)
	added := fixture.addPasskey(t, tok, auth, "x")

	fixture.store.set("ListPasskeys", errBoom)
	_, err = fixture.svc.ListPasskeys(ctx, added.Session.Token)
	require.ErrorIs(t, err, errBoom)
	_, err = fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err, "a usernameless begin reads no passkeys")
	fixture.store.set("ListPasskeys", nil)
	fixture.clk.Advance(16 * time.Minute) // the password limit is per 15 minutes
	fixture.store.set("DeletePasskey", errBoom)
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, added.Session.Token, added.Passkey.ID, testPassword)
	require.ErrorIs(t, err, errBoom)
	fixture.store.set("DeletePasskey", nil)

	begin, err = fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err)
	fixture.store.set("RecordPasskeyUse", errBoom)
	_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", auth.Get(begin.OptionsJSON))
	require.ErrorIs(t, err, errBoom, "a store failure is not a refusal")
	fixture.store.set("RecordPasskeyUse", nil)

	begin, err = fixture.svc.BeginPasskeyLogin(ctx, fixture.c, "")
	require.NoError(t, err)
	fixture.store.set("ListPasskeys", errBoom)
	_, err = fixture.svc.FinishPasskeyLogin(ctx, fixture.c, begin.ChallengeToken, "", auth.Get(begin.OptionsJSON))
	require.ErrorIs(t, err, errBoom, "a failed user lookup is not a refusal")
	fixture.store.set("ListPasskeys", nil)
}

func TestPasskeysNeedAHostName(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	for _, url := range []string{"https://203.0.113.7", "https://[2001:db8::1]:8443"} {
		d := fixture.deps
		_, err := New(d, Config{Argon2: cheap, ConsoleURL: url})
		require.Error(t, err, url)
		assert.NotContains(t, err.Error(), "203.0.113", "the URL is not echoed")
	}
	cfg := Config{}.withDefaults()
	assert.Equal(t, 5*time.Minute, cfg.PasskeyChallengeTTL)
}

// flagPasskey makes auth a flagged (possibly cloned) passkey.
func (f *fixture) flagPasskey(t *testing.T, auth *passkeytest.Authenticator) {
	t.Helper()
	auth.SignCount = 9
	_, err := f.loginWithPasskey(t, auth)
	require.NoError(t, err)
	auth.SignCount = 2
	_, err = f.loginWithPasskey(t, auth)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestFirstPasskeyIssuesRecoveryCodes(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	_, _, _, added := fixture.passkeyUser(t, "a@example.com")

	require.Len(t, added.RecoveryCodes, RecoveryCodeCount)
	left, err := fixture.svc.RecoveryCodesLeft(t.Context(), added.Session.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount, left)
}

func TestPasskeyOnlyUserRecoversWithARecoveryCode(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, user, auth, added := fixture.passkeyUser(t, "a@example.com")
	fixture.flagPasskey(t, auth)
	recoveryCode := added.RecoveryCodes[0]

	login, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	require.NotEmpty(t, login.MFAToken, "a flagged passkey still means a second step")
	session, err := fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "", recoveryCode)
	require.NoError(t, err)
	_, err = fixture.svc.Authenticate(ctx, session.Token)
	require.NoError(t, err)
	assert.Contains(t, fixture.auditOf(t, user.ID), "identity.recovery_code_used OK", "spending a code is audited")

	login, err = fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "", recoveryCode)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "a recovery code works once")
	_, err = fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "", added.RecoveryCodes[1])
	require.NoError(t, err, "the other codes still work")

	left, err := fixture.svc.RecoveryCodesLeft(ctx, session.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount-2, left)
}

func TestPasskeyOnlyUserCannotUseATOTPCode(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	fixture.passkeyUser(t, "a@example.com")
	login, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "123456", "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestUserWithoutSecondFactorCannotUseARecoveryCode(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	_, _, _, added := fixture.passkeyUser(t, "a@example.com")
	login, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)

	// Codes left behind by a removed passkey open nothing.
	list, err := fixture.svc.ListPasskeys(ctx, added.Session.Token)
	require.NoError(t, err)
	_, err = fixture.svc.DeletePasskey(ctx, fixture.c, added.Session.Token, list[0].ID, testPassword)
	require.NoError(t, err)
	_, err = fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "", added.RecoveryCodes[0])
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestPasskeyAddedToTOTPUserKeepsTheRecoveryCodes(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	tok, _ := fixture.signup(t, "a@example.com")
	_, codes := fixture.enableTOTP(t, tok)
	fixture.clk.Advance(time.Minute)
	login, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	session, err := fixture.svc.LoginMFA(ctx, fixture.c, login.MFAToken, "", codes[0])
	require.NoError(t, err, "a TOTP user recovers with a code as before")

	added := fixture.addPasskey(t, session.Token, newAuthenticator(t), "Phone")
	assert.Empty(t, added.RecoveryCodes, "the user already has codes")
	left, err := fixture.svc.RecoveryCodesLeft(ctx, added.Session.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount-1, left, "the codes are not replaced: the spent one stays spent")

	// Turning TOTP off keeps the codes that now guard the passkey.
	fixture.clk.Advance(time.Minute)
	next, err := fixture.svc.DisableTOTP(ctx, fixture.c, added.Session.Token, testPassword, "", codes[1])
	require.NoError(t, err)
	left, err = fixture.svc.RecoveryCodesLeft(ctx, next.Token)
	require.NoError(t, err)
	assert.Equal(t, RecoveryCodeCount-2, left, "the codes outlive TOTP while a passkey remains")
}
