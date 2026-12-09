package identity

import (
	"context"
	"crypto/rand"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// legacyTOTP turns TOTP on for an account directly in the store, as an
// account could have it from before second factors needed a verified
// address.
func (f *fixture) legacyTOTP(t *testing.T, u model.UserID) {
	t.Helper()
	ctx := t.Context()
	secret, err := newTOTPSecret(rand.Reader)
	require.NoError(t, err)
	sealed, err := f.deps.Keys.Encrypt(ctx, secret, totpAAD(u))
	require.NoError(t, err)
	require.NoError(t, f.store.IdentityStore.PutPendingTOTP(ctx, u, sealed))
	_, h, err := newRecoveryCode(rand.Reader)
	require.NoError(t, err)
	require.NoError(t, f.store.IdentityStore.EnableTOTP(ctx, u, 1, f.clk.Now(), [][]byte{h}))
}

func (f *fixture) user(t *testing.T, email string) model.User {
	t.Helper()
	u, err := f.store.GetUserByEmail(t.Context(), email)
	require.NoError(t, err)
	return u
}

// Regression (account pre-hijacking): an attacker who registers the
// victim's address first must not keep the account once the victim signs
// up and proves the mailbox: not their password, sessions or second factor.
// The two sign-ups use different passwords.
func TestPreHijackedAccountIsReclaimed(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	const victim, attackerPW, victimPW = "victim@corp.example", "attacker chosen password", "victim chosen password"

	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, victim, attackerPW))
	attackersLink := tokenIn(t, fixture.mail.last(t, victim))
	res, err := fixture.svc.Login(ctx, fixture.c, victim, attackerPW)
	require.NoError(t, err, "an unverified account can sign in")
	attacker := res.Session.Token
	_, err = fixture.svc.EnrollTOTP(ctx, fixture.c, attacker, attackerPW)
	requireReason(t, err, reason.UnauthorizedScope)
	_, _, err = fixture.svc.ConfirmTOTP(ctx, fixture.c, attacker, "123456")
	requireReason(t, err, reason.UnauthorizedScope)
	fixture.legacyTOTP(t, fixture.user(t, victim).ID)

	// The victim signs up with their own password and gets the generic answer.
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, victim, victimPW))
	_, err = fixture.svc.Authenticate(ctx, attacker)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the attacker's session ended")
	u := fixture.user(t, victim)
	assert.False(t, u.TOTPEnabled(), "the attacker's second factor is gone")
	assert.Empty(t, u.TOTPSealed)
	for _, p := range []string{attackerPW, victimPW} {
		_, err = fixture.svc.Login(ctx, fixture.c, victim, p)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "no password chosen at sign-up is kept")
	}

	// Following the attacker's verification link confirms an account whose
	// password nobody knows.
	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, attackersLink))
	_, err = fixture.svc.Login(ctx, fixture.c, victim, attackerPW)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the attacker's password still does not work")

	// The mail the victim's sign-up sent lets the mailbox owner choose it.
	finish := fixture.mail.last(t, victim)
	assert.Contains(t, finish.Subject, "Finish setting up")
	require.NoError(t, fixture.svc.CompletePasswordReset(ctx, fixture.c, tokenIn(t, finish), victimPW))
	res, err = fixture.svc.Login(ctx, fixture.c, victim, victimPW)
	require.NoError(t, err)
	require.NotNil(t, res.Session, "no second step the victim never set up")
	assert.Empty(t, res.MFAToken)
	_, _, err = fixture.svc.CreateOrganization(ctx, fixture.c, res.Session.Token, "victim-org", "Victim")
	require.NoError(t, err)
}

// Regression (the reverse order): an attacker who signs up again after the
// victim, and keeps doing so, cannot plant a password that the victim then
// confirms by following a verification link.
func TestLaterSignUpCannotPlantPassword(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	const victim, attackerPW, victimPW = "victim@corp.example", "attacker chosen password", "victim chosen password"

	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, victim, victimPW))
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, victim, attackerPW))
	require.NoError(t, fixture.svc.ResendVerification(ctx, fixture.c, victim))
	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, tokenIn(t, fixture.mail.last(t, victim))))
	assert.True(t, fixture.user(t, victim).EmailVerified())
	for _, p := range []string{attackerPW, victimPW} {
		_, err := fixture.svc.Login(ctx, fixture.c, victim, p)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "no password chosen at sign-up is kept")
	}
	// The mailbox owner sets the password through a reset.
	require.NoError(t, fixture.svc.RequestPasswordReset(ctx, fixture.c, victim))
	require.NoError(t, fixture.svc.CompletePasswordReset(ctx, fixture.c, tokenIn(t, fixture.mail.last(t, victim)), victimPW))
	_, err := fixture.svc.Login(ctx, fixture.c, victim, victimPW)
	require.NoError(t, err)
}

// Regression: the first verification ends every session and clears any
// second factor set up before it; a later verification link changes
// nothing for a verified account.
func TestVerifyEmailEndsEarlierSetup(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword))
	first := tokenIn(t, fixture.mail.last(t, "a@example.com"))
	require.NoError(t, fixture.svc.ResendVerification(ctx, fixture.c, "a@example.com"))
	second := tokenIn(t, fixture.mail.last(t, "a@example.com"))
	res, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	fixture.legacyTOTP(t, fixture.user(t, "a@example.com").ID)

	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, first))
	_, err = fixture.svc.Authenticate(ctx, res.Session.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	u := fixture.user(t, "a@example.com")
	assert.True(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled())

	res, err = fixture.svc.Login(ctx, fixture.c, "a@example.com", testPassword)
	require.NoError(t, err)
	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, second))
	_, err = fixture.svc.Authenticate(ctx, res.Session.Token)
	require.NoError(t, err, "verifying a verified account again ends nothing")
}

// Regression: a reset that proves the mailbox of an unverified account also
// clears a second factor set up before it.
func TestPasswordResetOfUnverifiedAccountClearsTOTP(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword))
	fixture.legacyTOTP(t, fixture.user(t, "a@example.com").ID)
	require.NoError(t, fixture.svc.RequestPasswordReset(ctx, fixture.c, "a@example.com"))
	tok := tokenIn(t, fixture.mail.last(t, "a@example.com"))

	fixture.store.set("DisableTOTP", errBoom)
	require.ErrorIs(t, fixture.svc.CompletePasswordReset(ctx, fixture.c, tok, "a brand new password"), errBoom)
	fixture.store.set("DisableTOTP", nil)
	require.NoError(t, fixture.svc.RequestPasswordReset(ctx, fixture.c, "a@example.com"))
	tok = tokenIn(t, fixture.mail.last(t, "a@example.com"))

	require.NoError(t, fixture.svc.CompletePasswordReset(ctx, fixture.c, tok, "a brand new password"))
	u := fixture.user(t, "a@example.com")
	assert.True(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled())
	res, err := fixture.svc.Login(ctx, fixture.c, "a@example.com", "a brand new password")
	require.NoError(t, err)
	assert.NotNil(t, res.Session)
}

func TestReclaimAndVerifyFailures(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword))
	fixture.legacyTOTP(t, fixture.user(t, "a@example.com").ID)

	// Sign-up over an unverified account: a failing step is logged and no
	// verification link goes out.
	for _, method := range []string{"ChangePassword", "DisableTOTP", "AppendIdentityEvent", "CreateToken"} {
		fixture.store.set(method, errBoom)
		before := len(fixture.mail.all())
		require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword), method)
		assert.Len(t, fixture.mail.all(), before, method)
		fixture.store.set(method, nil)
	}

	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword))
	fixture.legacyTOTP(t, fixture.user(t, "a@example.com").ID)
	fixture.clk.Advance(time.Hour) // a fresh per-address mail allowance
	require.NoError(t, fixture.svc.ResendVerification(ctx, fixture.c, "a@example.com"))
	tok := tokenIn(t, fixture.mail.last(t, "a@example.com"))
	for _, method := range []string{"GetUser", "RevokeUserSessions", "DisableTOTP", "MarkEmailVerified"} {
		fixture.store.set(method, errBoom)
		require.ErrorIs(t, fixture.svc.VerifyEmail(ctx, fixture.c, tok), errBoom, method)
		fixture.store.set(method, nil)
		fixture.clk.Advance(time.Hour) // a fresh per-address mail allowance
		require.NoError(t, fixture.svc.ResendVerification(ctx, fixture.c, "a@example.com"))
		tok = tokenIn(t, fixture.mail.last(t, "a@example.com"))
	}
	// The second revocation, after the address is marked verified.
	var mu sync.Mutex
	calls := 0
	fixture.store.before("RevokeUserSessions", func() {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 2 {
			fixture.store.set("RevokeUserSessions", errBoom)
		}
	})
	require.ErrorIs(t, fixture.svc.VerifyEmail(ctx, fixture.c, tok), errBoom)
}

// Regression (account enumeration by timing): for an unknown address and a
// known one, sign-up, resend and reset make the same calls before they
// answer; the token, the mail and the audit event come later.
func TestAnswersDoTheSameWorkForEveryAddress(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "known@example.com", testPassword))
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "verified@example.com", testPassword))
	require.NoError(t, fixture.svc.VerifyEmail(ctx, fixture.c, tokenIn(t, fixture.mail.last(t, "verified@example.com"))))

	var mu sync.Mutex
	var queued []func()
	svc := fixture.with(t, func(d *Deps) {
		d.Spawn = func(step func()) {
			mu.Lock()
			defer mu.Unlock()
			queued = append(queued, step)
		}
	})
	sameWork := func(name string, call func(email string) error, known, unknown string) {
		t.Helper()
		mails := len(fixture.mail.all())
		calls := fixture.store.record()
		require.NoError(t, call(known), name)
		knownCalls := calls()
		calls = fixture.store.record()
		require.NoError(t, call(unknown), name)
		assert.Equal(t, knownCalls, calls(), name+": same store calls before the answer")
		assert.Len(t, fixture.mail.all(), mails, name+": no mail before the answer")
	}
	sameWork("reset", func(e string) error { return svc.RequestPasswordReset(ctx, Client{IP: "198.51.100.1"}, e) },
		"known@example.com", "nobody@example.com")
	sameWork("resend", func(e string) error { return svc.ResendVerification(ctx, Client{IP: "198.51.100.2"}, e) },
		"known@example.com", "nobody@example.com")
	sameWork("resend to a verified account", func(e string) error { return svc.ResendVerification(ctx, Client{IP: "198.51.100.3"}, e) },
		"verified@example.com", "nobody@example.com")
	n := 0
	sameWork("sign-up", func(e string) error {
		n++
		if e == "" {
			e = "new" + string(rune('a'+n)) + "@example.com"
		}
		return svc.SignUp(ctx, Client{IP: "198.51.100.4"}, e, testPassword)
	}, "verified@example.com", "")

	mu.Lock()
	steps := queued
	mu.Unlock()
	require.Len(t, steps, 4, "reset, resend, the taken sign-up's notice and the new sign-up")
	for _, step := range steps {
		step()
	}
	assert.Contains(t, fixture.mail.last(t, "known@example.com").Subject, "Confirm your e-mail")
	assert.Contains(t, fixture.mail.last(t, "verified@example.com").Subject, "Sign-up attempt")
}

// blockingMailer holds every Send until release is closed.
type blockingMailer struct {
	sentMail
	release chan struct{}
	started chan struct{}
}

func (m *blockingMailer) Send(ctx context.Context, x Mail) error {
	m.started <- struct{}{}
	<-m.release
	return m.sentMail.Send(ctx, x)
}

func TestBackgroundSteps(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	require.NoError(t, fixture.svc.SignUp(ctx, fixture.c, "a@example.com", testPassword))
	mailer := &blockingMailer{release: make(chan struct{}), started: make(chan struct{}, 1)}
	svc := fixture.with(t, func(d *Deps) { d.Spawn, d.Mailer = nil, mailer })

	reqCtx, cancel := context.WithCancel(ctx)
	require.NoError(t, svc.RequestPasswordReset(reqCtx, fixture.c, "a@example.com"), "answers while the mail is still being sent")
	cancel()
	<-mailer.started
	short, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	require.ErrorIs(t, svc.Close(short), context.DeadlineExceeded, "Close waits for the step")
	close(mailer.release)
	require.NoError(t, svc.Close(ctx))
	m := mailer.last(t, "a@example.com")
	assert.Contains(t, m.Subject, "Reset", "the step outlived the canceled request")

	// When every slot is taken, a step is dropped and logged.
	for range cap(svc.slots) {
		svc.slots <- struct{}{}
	}
	ran := false
	svc.later(ctx, "test", func(context.Context) error { ran = true; return nil })
	assert.False(t, ran)
	assert.Contains(t, fixture.logs.String(), "identity background step dropped")
}

// Regression: token endpoints are limited per client address before a
// failure is written to the identity trail.
func TestTokenAttemptsAreLimitedPerAddress(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	client := Client{IP: "203.0.113.9"}
	random := func(k Kind) string {
		tok, _, err := NewToken(k, rand.Reader)
		require.NoError(t, err)
		return tok
	}
	for i := range limitTokenIP.Limit {
		var err error
		switch i % 3 {
		case 0:
			err = fixture.svc.VerifyEmail(ctx, client, random(KindVerifyEmail))
		case 1:
			_, err = fixture.svc.LoginMFA(ctx, client, random(KindMFALogin), "123456", "")
		default:
			err = fixture.svc.CompletePasswordReset(ctx, client, random(KindResetPass), "a brand new password")
		}
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	events := len(fixture.events(t))
	requireReason(t, fixture.svc.VerifyEmail(ctx, client, random(KindVerifyEmail)), reason.RateLimited)
	_, err := fixture.svc.LoginMFA(ctx, client, random(KindMFALogin), "123456", "")
	requireReason(t, err, reason.RateLimited)
	requireReason(t, fixture.svc.CompletePasswordReset(ctx, client, random(KindResetPass), "a brand new password"), reason.RateLimited)
	assert.Len(t, fixture.events(t), events, "a refused attempt writes nothing")
	require.ErrorIs(t, fixture.svc.VerifyEmail(ctx, Client{IP: "203.0.113.10"}, random(KindVerifyEmail)), model.ErrUnauthenticated,
		"another address has its own allowance")
}

// events lists the identity events not tied to a user (failed attempts with
// an unknown token).
func (f *fixture) events(t *testing.T) []model.IdentityEvent {
	t.Helper()
	var out []model.IdentityEvent
	page := model.PageRequest{Size: model.MaxPageSize}
	for {
		p, err := f.store.ListIdentityEvents(t.Context(), "", page)
		require.NoError(t, err)
		out = append(out, p.Items...)
		if p.NextCursor == "" {
			return out
		}
		page.Cursor = p.NextCursor
	}
}

// Regression: an inviter's allowance does not grow with the number of
// organizations they create.
func TestInvitationLimitPerInviter(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, _ := fixture.signup(t, "owner@example.com")
	orgs := []model.OrgID{fixture.org(t, owner, "acme"), fixture.org(t, owner, "acme-two")}
	for i := range limitInviteUser.Limit {
		org := orgs[i%2]
		inv, err := fixture.svc.CreateInvitation(ctx, fixture.c, owner, org, "p"+strconv.Itoa(i)+"@example.com", model.RoleMarketer)
		require.NoError(t, err)
		require.NoError(t, fixture.svc.RevokeInvitation(ctx, fixture.c, owner, org, inv.ID))
	}
	third := fixture.org(t, owner, "acme-three")
	_, err := fixture.svc.CreateInvitation(ctx, fixture.c, owner, third, "over@example.com", model.RoleMarketer)
	requireReason(t, err, reason.RateLimited)
}

// Regression: a role change decided on a role that changes before the
// store write is judged again on the locked rows.
func TestMemberChangesUseLockedRoles(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	owner, ownerU := fixture.signup(t, "owner@example.com")
	org := fixture.org(t, owner, "acme")
	admin, _ := fixture.join(t, owner, org, "admin@example.com", model.RoleAdmin)
	_, devU := fixture.join(t, owner, org, "dev@example.com", model.RoleDeveloper)

	// An owner promotes the developer while the admin's demotion is in
	// flight: the admin may no longer touch them.
	promote := func() {
		_, err := fixture.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, devU.ID, model.RoleOwner)
		require.NoError(t, err)
	}
	fixture.store.before("SetMemberRole", promote)
	_, err := fixture.svc.UpdateMemberRole(ctx, fixture.c, admin, org, devU.ID, model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	fixture.store.before("SetMemberRole", nil)
	m, err := fixture.store.GetMembership(ctx, org, devU.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, m.Role, "the owner stays an owner")

	// The admin is demoted while its removal of a member is in flight.
	_, err = fixture.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, devU.ID, model.RoleDeveloper)
	require.NoError(t, err)
	adminU := fixture.user(t, "admin@example.com")
	fixture.store.before("RemoveMember", func() {
		_, err := fixture.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, adminU.ID, model.RoleDeveloper)
		require.NoError(t, err)
	})
	require.ErrorIs(t, fixture.svc.RemoveMember(ctx, fixture.c, admin, org, devU.ID), model.ErrPermissionDenied)
	_, err = fixture.store.GetMembership(ctx, org, devU.ID)
	require.NoError(t, err, "the member was not removed")
}

func TestContestedSignUpNeedsRandomness(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", testPassword))
	hash := f.user(t, "a@example.com").PasswordHash
	before := len(f.mail.all())
	f.svc.d.Rand = emptyRand{}
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", "another password!"), "the answer stays generic")
	assert.Len(t, f.mail.all(), before, "no link without an unusable password")
	assert.Equal(t, hash, f.user(t, "a@example.com").PasswordHash, "the account is unchanged")
	assert.Contains(t, f.logs.String(), "identity background step failed")
}
