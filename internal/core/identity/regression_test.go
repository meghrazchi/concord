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
	f := newFixture(t)
	ctx := t.Context()
	const victim, attackerPW, victimPW = "victim@corp.example", "attacker chosen password", "victim chosen password"

	require.NoError(t, f.svc.SignUp(ctx, f.c, victim, attackerPW))
	attackersLink := tokenIn(t, f.mail.last(t, victim))
	res, err := f.svc.Login(ctx, f.c, victim, attackerPW)
	require.NoError(t, err, "an unverified account can sign in")
	attacker := res.Session.Token
	_, err = f.svc.EnrollTOTP(ctx, f.c, attacker, attackerPW)
	requireReason(t, err, reason.UnauthorizedScope)
	_, _, err = f.svc.ConfirmTOTP(ctx, f.c, attacker, "123456")
	requireReason(t, err, reason.UnauthorizedScope)
	f.legacyTOTP(t, f.user(t, victim).ID)

	// The victim signs up with their own password and gets the generic answer.
	require.NoError(t, f.svc.SignUp(ctx, f.c, victim, victimPW))
	_, err = f.svc.Authenticate(ctx, attacker)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the attacker's session ended")
	u := f.user(t, victim)
	assert.False(t, u.TOTPEnabled(), "the attacker's second factor is gone")
	assert.Empty(t, u.TOTPSealed)
	for _, p := range []string{attackerPW, victimPW} {
		_, err = f.svc.Login(ctx, f.c, victim, p)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "no password chosen at sign-up is kept")
	}

	// Following the attacker's verification link confirms an account whose
	// password nobody knows.
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, attackersLink))
	_, err = f.svc.Login(ctx, f.c, victim, attackerPW)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "the attacker's password still does not work")

	// The mail the victim's sign-up sent lets the mailbox owner choose it.
	finish := f.mail.last(t, victim)
	assert.Contains(t, finish.Subject, "Finish setting up")
	require.NoError(t, f.svc.CompletePasswordReset(ctx, f.c, tokenIn(t, finish), victimPW))
	res, err = f.svc.Login(ctx, f.c, victim, victimPW)
	require.NoError(t, err)
	require.NotNil(t, res.Session, "no second step the victim never set up")
	assert.Empty(t, res.MFAToken)
	_, _, err = f.svc.CreateOrganization(ctx, f.c, res.Session.Token, "victim-org", "Victim")
	require.NoError(t, err)
}

// Regression (the reverse order): an attacker who signs up again after the
// victim, and keeps doing so, cannot plant a password that the victim then
// confirms by following a verification link.
func TestLaterSignUpCannotPlantPassword(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	const victim, attackerPW, victimPW = "victim@corp.example", "attacker chosen password", "victim chosen password"

	require.NoError(t, f.svc.SignUp(ctx, f.c, victim, victimPW))
	require.NoError(t, f.svc.SignUp(ctx, f.c, victim, attackerPW))
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, victim))
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, tokenIn(t, f.mail.last(t, victim))))
	assert.True(t, f.user(t, victim).EmailVerified())
	for _, p := range []string{attackerPW, victimPW} {
		_, err := f.svc.Login(ctx, f.c, victim, p)
		require.ErrorIs(t, err, model.ErrUnauthenticated, "no password chosen at sign-up is kept")
	}
	// The mailbox owner sets the password through a reset.
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, victim))
	require.NoError(t, f.svc.CompletePasswordReset(ctx, f.c, tokenIn(t, f.mail.last(t, victim)), victimPW))
	_, err := f.svc.Login(ctx, f.c, victim, victimPW)
	require.NoError(t, err)
}

// Regression: the first verification ends every session and clears any
// second factor set up before it; a later verification link changes
// nothing for a verified account.
func TestVerifyEmailEndsEarlierSetup(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	first := tokenIn(t, f.mail.last(t, "a@example.com"))
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"))
	second := tokenIn(t, f.mail.last(t, "a@example.com"))
	res, err := f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	f.legacyTOTP(t, f.user(t, "a@example.com").ID)

	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, first))
	_, err = f.svc.Authenticate(ctx, res.Session.Token)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	u := f.user(t, "a@example.com")
	assert.True(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled())

	res, err = f.svc.Login(ctx, f.c, "a@example.com", pw)
	require.NoError(t, err)
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, second))
	_, err = f.svc.Authenticate(ctx, res.Session.Token)
	require.NoError(t, err, "verifying a verified account again ends nothing")
}

// Regression: a reset that proves the mailbox of an unverified account also
// clears a second factor set up before it.
func TestPasswordResetOfUnverifiedAccountClearsTOTP(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	f.legacyTOTP(t, f.user(t, "a@example.com").ID)
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"))
	tok := tokenIn(t, f.mail.last(t, "a@example.com"))

	f.store.set("DisableTOTP", errBoom)
	require.ErrorIs(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "a brand new password"), errBoom)
	f.store.set("DisableTOTP", nil)
	require.NoError(t, f.svc.RequestPasswordReset(ctx, f.c, "a@example.com"))
	tok = tokenIn(t, f.mail.last(t, "a@example.com"))

	require.NoError(t, f.svc.CompletePasswordReset(ctx, f.c, tok, "a brand new password"))
	u := f.user(t, "a@example.com")
	assert.True(t, u.EmailVerified())
	assert.False(t, u.TOTPEnabled())
	res, err := f.svc.Login(ctx, f.c, "a@example.com", "a brand new password")
	require.NoError(t, err)
	assert.NotNil(t, res.Session)
}

func TestReclaimAndVerifyFailures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	f.legacyTOTP(t, f.user(t, "a@example.com").ID)

	// Sign-up over an unverified account: a failing step is logged and no
	// verification link goes out.
	for _, method := range []string{"ChangePassword", "DisableTOTP", "AppendIdentityEvent", "CreateToken"} {
		f.store.set(method, errBoom)
		before := len(f.mail.all())
		require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw), method)
		assert.Len(t, f.mail.all(), before, method)
		f.store.set(method, nil)
	}

	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	f.legacyTOTP(t, f.user(t, "a@example.com").ID)
	f.clk.Advance(time.Hour) // a fresh per-address mail allowance
	require.NoError(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"))
	tok := tokenIn(t, f.mail.last(t, "a@example.com"))
	for _, method := range []string{"GetUser", "RevokeUserSessions", "DisableTOTP", "MarkEmailVerified"} {
		f.store.set(method, errBoom)
		require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), errBoom, method)
		f.store.set(method, nil)
		f.clk.Advance(time.Hour) // a fresh per-address mail allowance
		require.NoError(t, f.svc.ResendVerification(ctx, f.c, "a@example.com"))
		tok = tokenIn(t, f.mail.last(t, "a@example.com"))
	}
	// The second revocation, after the address is marked verified.
	var mu sync.Mutex
	calls := 0
	f.store.before("RevokeUserSessions", func() {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 2 {
			f.store.set("RevokeUserSessions", errBoom)
		}
	})
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, f.c, tok), errBoom)
}

// Regression (account enumeration by timing): for an unknown address and a
// known one, sign-up, resend and reset make the same calls before they
// answer; the token, the mail and the audit event come later.
func TestAnswersDoTheSameWorkForEveryAddress(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "known@example.com", pw))
	require.NoError(t, f.svc.SignUp(ctx, f.c, "verified@example.com", pw))
	require.NoError(t, f.svc.VerifyEmail(ctx, f.c, tokenIn(t, f.mail.last(t, "verified@example.com"))))

	var mu sync.Mutex
	var queued []func()
	svc := f.with(t, func(d *Deps) {
		d.Spawn = func(step func()) {
			mu.Lock()
			defer mu.Unlock()
			queued = append(queued, step)
		}
	})
	sameWork := func(name string, call func(email string) error, known, unknown string) {
		t.Helper()
		mails := len(f.mail.all())
		calls := f.store.record()
		require.NoError(t, call(known), name)
		knownCalls := calls()
		calls = f.store.record()
		require.NoError(t, call(unknown), name)
		assert.Equal(t, knownCalls, calls(), name+": same store calls before the answer")
		assert.Len(t, f.mail.all(), mails, name+": no mail before the answer")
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
		return svc.SignUp(ctx, Client{IP: "198.51.100.4"}, e, pw)
	}, "verified@example.com", "")

	mu.Lock()
	steps := queued
	mu.Unlock()
	require.Len(t, steps, 4, "reset, resend, the taken sign-up's notice and the new sign-up")
	for _, step := range steps {
		step()
	}
	assert.Contains(t, f.mail.last(t, "known@example.com").Subject, "Confirm your e-mail")
	assert.Contains(t, f.mail.last(t, "verified@example.com").Subject, "Sign-up attempt")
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
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	mailer := &blockingMailer{release: make(chan struct{}), started: make(chan struct{}, 1)}
	svc := f.with(t, func(d *Deps) { d.Spawn, d.Mailer = nil, mailer })

	reqCtx, cancel := context.WithCancel(ctx)
	require.NoError(t, svc.RequestPasswordReset(reqCtx, f.c, "a@example.com"), "answers while the mail is still being sent")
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
	assert.Contains(t, f.logs.String(), "identity background step dropped")
}

// Regression: token endpoints are limited per client address before a
// failure is written to the identity trail.
func TestTokenAttemptsAreLimitedPerAddress(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	c := Client{IP: "203.0.113.9"}
	random := func(k Kind) string {
		tok, _, err := NewToken(k, rand.Reader)
		require.NoError(t, err)
		return tok
	}
	for i := range limitTokenIP.Limit {
		var err error
		switch i % 3 {
		case 0:
			err = f.svc.VerifyEmail(ctx, c, random(KindVerifyEmail))
		case 1:
			_, err = f.svc.LoginMFA(ctx, c, random(KindMFALogin), "123456", "")
		default:
			err = f.svc.CompletePasswordReset(ctx, c, random(KindResetPass), "a brand new password")
		}
		require.ErrorIs(t, err, model.ErrUnauthenticated)
	}
	events := len(f.events(t))
	requireReason(t, f.svc.VerifyEmail(ctx, c, random(KindVerifyEmail)), reason.RateLimited)
	_, err := f.svc.LoginMFA(ctx, c, random(KindMFALogin), "123456", "")
	requireReason(t, err, reason.RateLimited)
	requireReason(t, f.svc.CompletePasswordReset(ctx, c, random(KindResetPass), "a brand new password"), reason.RateLimited)
	assert.Len(t, f.events(t), events, "a refused attempt writes nothing")
	require.ErrorIs(t, f.svc.VerifyEmail(ctx, Client{IP: "203.0.113.10"}, random(KindVerifyEmail)), model.ErrUnauthenticated,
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
	f := newFixture(t)
	ctx := t.Context()
	owner, _ := f.signup(t, "owner@example.com")
	orgs := []model.OrgID{f.org(t, owner, "acme"), f.org(t, owner, "acme-two")}
	for i := range limitInviteUser.Limit {
		org := orgs[i%2]
		inv, err := f.svc.CreateInvitation(ctx, f.c, owner, org, "p"+strconv.Itoa(i)+"@example.com", model.RoleMarketer)
		require.NoError(t, err)
		require.NoError(t, f.svc.RevokeInvitation(ctx, f.c, owner, org, inv.ID))
	}
	third := f.org(t, owner, "acme-three")
	_, err := f.svc.CreateInvitation(ctx, f.c, owner, third, "over@example.com", model.RoleMarketer)
	requireReason(t, err, reason.RateLimited)
}

// Regression: a role change decided on a role that changes before the
// store write is judged again on the locked rows.
func TestMemberChangesUseLockedRoles(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	owner, ownerU := f.signup(t, "owner@example.com")
	org := f.org(t, owner, "acme")
	admin, _ := f.join(t, owner, org, "admin@example.com", model.RoleAdmin)
	_, devU := f.join(t, owner, org, "dev@example.com", model.RoleDeveloper)

	// An owner promotes the developer while the admin's demotion is in
	// flight: the admin may no longer touch them.
	promote := func() {
		_, err := f.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, devU.ID, model.RoleOwner)
		require.NoError(t, err)
	}
	f.store.before("SetMemberRole", promote)
	_, err := f.svc.UpdateMemberRole(ctx, f.c, admin, org, devU.ID, model.RoleMarketer)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	f.store.before("SetMemberRole", nil)
	m, err := f.store.GetMembership(ctx, org, devU.ID)
	require.NoError(t, err)
	assert.Equal(t, model.RoleOwner, m.Role, "the owner stays an owner")

	// The admin is demoted while its removal of a member is in flight.
	_, err = f.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, devU.ID, model.RoleDeveloper)
	require.NoError(t, err)
	adminU := f.user(t, "admin@example.com")
	f.store.before("RemoveMember", func() {
		_, err := f.store.IdentityStore.SetMemberRole(ctx, org, ownerU.ID, adminU.ID, model.RoleDeveloper)
		require.NoError(t, err)
	})
	require.ErrorIs(t, f.svc.RemoveMember(ctx, f.c, admin, org, devU.ID), model.ErrPermissionDenied)
	_, err = f.store.GetMembership(ctx, org, devU.ID)
	require.NoError(t, err, "the member was not removed")
}

func TestContestedSignUpNeedsRandomness(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", pw))
	hash := f.user(t, "a@example.com").PasswordHash
	before := len(f.mail.all())
	f.svc.d.Rand = emptyRand{}
	require.NoError(t, f.svc.SignUp(ctx, f.c, "a@example.com", "another password!"), "the answer stays generic")
	assert.Len(t, f.mail.all(), before, "no link without an unusable password")
	assert.Equal(t, hash, f.user(t, "a@example.com").PasswordHash, "the account is unchanged")
	assert.Contains(t, f.logs.String(), "identity background step failed")
}
