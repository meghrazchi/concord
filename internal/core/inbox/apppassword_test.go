package inbox_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// appPasswordFixture is a fixture with inbound mail enabled on domA and the
// mailbox ana@acme.example.
type appPasswordFixture struct {
	*fixture
	ana inbox.MailboxView
}

func newAppPasswordFixture(t *testing.T) *appPasswordFixture {
	t.Helper()
	env := newFixture(t)
	env.enable(env.adminA, env.domA)
	return &appPasswordFixture{fixture: env, ana: env.mailbox(env.adminA, env.domA, "ana")}
}

func (env *appPasswordFixture) create(label string) inbox.CreatedAppPassword {
	env.t.Helper()
	created, err := env.svc.CreateAppPassword(env.t.Context(), env.adminA, inbox.CreateAppPasswordInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: label, IdempotencyKey: key(),
	})
	require.NoError(env.t, err)
	return created
}

func (env *appPasswordFixture) revoke(id model.AppPasswordID) (model.AppPassword, error) {
	return env.svc.RevokeAppPassword(env.t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), string(id), key())
}

func (env *appPasswordFixture) hashesOf(mailboxID model.MailboxID) []model.AppPassword {
	env.t.Helper()
	byMailbox, err := env.svc.ListMailboxAppPasswords(env.t.Context(), string(env.orgA), []model.MailboxID{mailboxID})
	require.NoError(env.t, err)
	return byMailbox[mailboxID]
}

func TestCreateAppPasswordSecret(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	first, second := env.create("Phone"), env.create("Laptop")

	for _, created := range []inbox.CreatedAppPassword{first, second} {
		assert.Len(t, created.Secret, model.AppPasswordLen)
		assert.True(t, model.ValidAppPasswordSecret(created.Secret), "only a-z and 2-7: typeable")
		assert.True(t, authn.ValidAppPassword(created.Secret), "the adapter's check agrees with the core's")
		assert.Equal(t, created.Secret[:model.AppPasswordKeyIDLen], created.AppPassword.KeyID)
		assert.Empty(t, created.AppPassword.SecretHash, "the hash is not returned")
		assert.True(t, strings.HasPrefix(string(created.AppPassword.ID), "apw_"))
		assert.Equal(t, env.ana.ID, created.AppPassword.MailboxID)
		assert.False(t, created.AppPassword.Revoked())
	}
	assert.NotEqual(t, first.Secret, second.Secret)
	assert.Equal(t, "Phone", first.AppPassword.Label)
}

func TestAppPasswordIsStoredAsArgon2idHash(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")

	stored := env.hashesOf(env.ana.ID)
	require.Len(t, stored, 1)
	hash := stored[0].SecretHash
	assert.True(t, strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$"), "a PHC string Stalwart verifies")
	assert.NotContains(t, hash, created.Secret)
	ok, err := credential.VerifySecret(hash, []byte(created.Secret))
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = credential.VerifySecret(hash, []byte(strings.Repeat("a", model.AppPasswordLen)))
	require.NoError(t, err)
	assert.False(t, ok)

	page, err := env.svc.ListAppPasswords(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Empty(t, page.Items[0].SecretHash, "listing never returns hashes")
}

func TestCreateAppPasswordValidatesInput(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	for name, label := range map[string]string{
		"empty": "", "blank": "   ", "too long": strings.Repeat("x", model.MaxDeviceLabelLen+1), "control character": "Phone\x00",
	} {
		_, err := env.svc.CreateAppPassword(t.Context(), env.adminA, inbox.CreateAppPasswordInput{
			DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: label,
		})
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	created := env.create("  " + strings.Repeat("é", model.MaxDeviceLabelLen) + "  ")
	assert.Len(t, []rune(created.AppPassword.Label), model.MaxDeviceLabelLen, "characters, not bytes; trimmed")

	_, err := env.svc.CreateAppPassword(t.Context(), env.adminA, inbox.CreateAppPasswordInput{
		DomainID: string(env.domA.ID), MailboxID: "mbx_nope", Label: "Phone",
	})
	require.ErrorIs(t, err, model.ErrInvalid, "malformed mailbox id")
	_, err = env.svc.CreateAppPassword(t.Context(), env.adminA, inbox.CreateAppPasswordInput{
		DomainID: string(env.domA.ID), MailboxID: string(model.NewMailboxID(env.uuid())), Label: "Phone",
	})
	require.ErrorIs(t, err, model.ErrNotFound, "unknown mailbox")
}

func TestAppPasswordScopes(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	manager := env.adminA
	manager.Scopes = []model.Scope{model.ScopeInboxRead, model.ScopeInboxWrite}
	reader := env.adminA
	reader.Scopes = []model.Scope{model.ScopeInboxRead}
	none := env.adminA
	none.OrgID = ""

	_, err := env.svc.CreateAppPassword(t.Context(), manager, inbox.CreateAppPasswordInput{DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: "x"})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "inbox:write does not open mailboxes")
	_, err = env.svc.RevokeAppPassword(t.Context(), manager, string(env.domA.ID), string(env.ana.ID), string(created.AppPassword.ID), "")
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.RevokeAppPassword(t.Context(), none, string(env.domA.ID), string(env.ana.ID), string(created.AppPassword.ID), "")
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	page, err := env.svc.ListAppPasswords(t.Context(), reader, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.NoError(t, err, "inbox:read lists")
	assert.Len(t, page.Items, 1)
	noRead := env.adminA
	noRead.Scopes = []model.Scope{model.ScopeInboxCredential}
	_, err = env.svc.ListAppPasswords(t.Context(), noRead, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}

func TestCreateAppPasswordIsIdempotent(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	in := inbox.CreateAppPasswordInput{DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: "Phone", IdempotencyKey: "apw-key-1"}
	first, err := env.svc.CreateAppPassword(t.Context(), env.adminA, in)
	require.NoError(t, err)
	again, err := env.svc.CreateAppPassword(t.Context(), env.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, first.Secret, again.Secret, "a replay returns the same secret")
	assert.Equal(t, first.AppPassword.ID, again.AppPassword.ID)
	assert.Len(t, env.hashesOf(env.ana.ID), 1, "no second app password")

	in.Label = "Tablet"
	_, err = env.svc.CreateAppPassword(t.Context(), env.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict, "same key, different request")
}

func TestAppPasswordCap(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	var first inbox.CreatedAppPassword
	for i := range model.MaxAppPasswordsPerMailbox {
		created := env.create("Device")
		if i == 0 {
			first = created
		}
	}
	_, err := env.svc.CreateAppPassword(t.Context(), env.adminA, inbox.CreateAppPasswordInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: "One too many",
	})
	require.Equal(t, reason.QuotaExceeded, reasonOf(err))

	other := env.mailbox(env.adminA, env.domA, "bo")
	_, err = env.svc.CreateAppPassword(t.Context(), env.adminA, inbox.CreateAppPasswordInput{
		DomainID: string(env.domA.ID), MailboxID: string(other.ID), Label: "Phone",
	})
	require.NoError(t, err, "the cap is per mailbox")

	_, err = env.revoke(first.AppPassword.ID)
	require.NoError(t, err)
	env.create("Replacement") // a revoked app password frees a slot
}

func TestRevokeAppPassword(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	keep, drop := env.create("Phone"), env.create("Laptop")

	revoked, err := env.revoke(drop.AppPassword.ID)
	require.NoError(t, err)
	assert.True(t, revoked.Revoked())
	assert.Empty(t, revoked.SecretHash)
	firstRevoke := revoked.RevokedAt
	env.clock.Advance(time.Hour)
	again, err := env.revoke(drop.AppPassword.ID)
	require.NoError(t, err, "revoking twice succeeds")
	assert.True(t, firstRevoke.Equal(again.RevokedAt), "and keeps the first time")

	active := env.hashesOf(env.ana.ID)
	require.Len(t, active, 1, "the mail server's secrets lose the revoked one")
	assert.Equal(t, keep.AppPassword.ID, active[0].ID)
	page, err := env.svc.ListAppPasswords(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.NoError(t, err)
	assert.Len(t, page.Items, 2, "the list keeps revoked ones")

	_, err = env.revoke(model.NewAppPasswordID(env.uuid()))
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.RevokeAppPassword(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), "apw_nope", "")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestAppPasswordAuditTrail(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	_, err := env.revoke(created.AppPassword.ID)
	require.NoError(t, err)
	_, err = env.revoke(created.AppPassword.ID)
	require.NoError(t, err)

	events, err := env.mem.Stores().Audit.ListAudit(t.Context(), env.orgA, model.AuditFilter{}, model.PageRequest{Size: 100})
	require.NoError(t, err)
	counts := map[string]int{}
	for _, e := range events.Items {
		counts[e.Action]++
		assert.NotContains(t, e.ActorID+e.ArgsSHA256+e.RequestID, created.Secret)
	}
	assert.Equal(t, 1, counts[inbox.ActionAppPasswordCreate])
	assert.Equal(t, 1, counts[inbox.ActionAppPasswordRevoke], "a second revoke is not audited again")
}

func TestAppPasswordsAreTenantIsolated(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	ctx := t.Context()
	in := inbox.CreateAppPasswordInput{DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Label: "Spy"}

	_, err := env.svc.CreateAppPassword(ctx, env.adminB, in)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.ListAppPasswords(ctx, env.adminB, string(env.domA.ID), string(env.ana.ID), model.PageRequest{})
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.RevokeAppPassword(ctx, env.adminB, string(env.domA.ID), string(env.ana.ID), string(created.AppPassword.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound)

	// Even naming its own domain, another organization finds no mailbox of A.
	env.enable(env.adminB, env.domB)
	in.DomainID = string(env.domB.ID)
	_, err = env.svc.CreateAppPassword(ctx, env.adminB, in)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.RevokeAppPassword(ctx, env.adminB, string(env.domB.ID), string(env.ana.ID), string(created.AppPassword.ID), "")
	require.ErrorIs(t, err, model.ErrNotFound)

	byMailbox, err := env.svc.ListMailboxAppPasswords(ctx, string(env.orgB), []model.MailboxID{env.ana.ID})
	require.NoError(t, err)
	assert.Empty(t, byMailbox, "the sync read is scoped to the organization it names")
	assert.Len(t, env.hashesOf(env.ana.ID), 1, "and nothing of A's changed")
}

func TestListMailboxAppPasswordsRejectsMalformedInput(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	_, err := env.svc.ListMailboxAppPasswords(t.Context(), "org_nope", nil)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = env.svc.ListMailboxAppPasswords(t.Context(), string(env.orgA), make([]model.MailboxID, 1001))
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestAuthenticateAppPassword(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	ctx := t.Context()

	principal, err := env.svc.AuthenticateAppPassword(ctx, "ana@acme.example", created.Secret)
	require.NoError(t, err)
	assert.Equal(t, env.orgA, principal.OrgID)
	assert.Equal(t, model.CredentialMailbox, principal.Kind)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, principal.Scopes, "send:tx only")
	assert.Equal(t, created.AppPassword.ID, principal.DeviceCredentialID)
	assert.Equal(t, env.ana.ID, principal.MailboxID)
	assert.Equal(t, "ana@acme.example", principal.MailboxAddress)
	assert.Empty(t, principal.CredentialID)
	assert.Empty(t, principal.AllowedFrom)
	assert.Equal(t, string(created.AppPassword.ID), principal.ActorID())

	principal, err = env.svc.AuthenticateAppPassword(ctx, "  ANA@Acme.Example ", created.Secret)
	require.NoError(t, err, "the address is canonicalized")
	assert.Equal(t, "ana@acme.example", principal.MailboxAddress)
}

func TestAuthenticateAppPasswordRefusals(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	revoked := env.create("Old")
	_, err := env.revoke(revoked.AppPassword.ID)
	require.NoError(t, err)
	env.enable(env.adminB, env.domB)
	env.mailbox(env.adminB, env.domB, "ana")

	samePrefixWrong := created.Secret[:model.AppPasswordKeyIDLen] + strings.Repeat("a", model.AppPasswordLen-model.AppPasswordKeyIDLen)
	cases := map[string]struct{ address, secret string }{
		"wrong password":           {"ana@acme.example", samePrefixWrong},
		"unknown prefix":           {"ana@acme.example", strings.Repeat("a", model.AppPasswordLen)},
		"revoked":                  {"ana@acme.example", revoked.Secret},
		"unknown mailbox":          {"nobody@acme.example", created.Secret},
		"unknown domain":           {"ana@unknown.example", created.Secret},
		"malformed address":        {"ana", created.Secret},
		"empty address":            {"", created.Secret},
		"too short":                {"ana@acme.example", created.Secret[:20]},
		"upper case secret":        {"ana@acme.example", strings.ToUpper(created.Secret)},
		"empty secret":             {"ana@acme.example", ""},
		"another org's mailbox":    {"ana@globex.example", created.Secret},
		"no mailbox on the domain": {"ana@tickets.acme.example", created.Secret},
	}
	for name, tc := range cases {
		_, err := env.svc.AuthenticateAppPassword(t.Context(), tc.address, tc.secret)
		require.ErrorIs(t, err, model.ErrUnauthenticated, name)
	}
}

func TestAuthenticateAppPasswordStopsWhenTheMailboxChanges(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	authenticate := func() error {
		_, err := env.svc.AuthenticateAppPassword(t.Context(), "ana@acme.example", created.Secret)
		return err
	}
	require.NoError(t, authenticate())

	_, err := env.revoke(created.AppPassword.ID)
	require.NoError(t, err)
	require.ErrorIs(t, authenticate(), model.ErrUnauthenticated, "a revocation is effective at once")

	again := env.create("Tablet")
	authenticateAgain := func() error {
		_, err := env.svc.AuthenticateAppPassword(t.Context(), "ana@acme.example", again.Secret)
		return err
	}
	require.NoError(t, authenticateAgain())
	inactive := false
	_, err = env.svc.UpdateMailbox(t.Context(), env.adminA, inbox.UpdateMailboxInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Active: &inactive, IdempotencyKey: key(),
	})
	require.NoError(t, err)
	require.ErrorIs(t, authenticateAgain(), model.ErrUnauthenticated, "an inactive mailbox does not log in")
	active := true
	_, err = env.svc.UpdateMailbox(t.Context(), env.adminA, inbox.UpdateMailboxInput{
		DomainID: string(env.domA.ID), MailboxID: string(env.ana.ID), Active: &active, IdempotencyKey: key(),
	})
	require.NoError(t, err)
	require.NoError(t, authenticateAgain())

	require.NoError(t, env.svc.DeleteMailbox(t.Context(), env.adminA, string(env.domA.ID), string(env.ana.ID), key()))
	require.ErrorIs(t, authenticateAgain(), model.ErrUnauthenticated, "a deleted mailbox takes its app passwords along")
}

func TestAuthenticateAppPasswordRevokedBehindTheServicesBack(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	_, err := env.svc.AuthenticateAppPassword(t.Context(), "ana@acme.example", created.Secret)
	require.NoError(t, err)

	// Revoked by another core replica: nothing is cached, so this one
	// refuses the very next login.
	_, err = env.mem.Stores().Inbox.RevokeAppPassword(t.Context(), env.orgA, env.ana.ID, created.AppPassword.ID, env.clock.Now())
	require.NoError(t, err)
	_, err = env.svc.AuthenticateAppPassword(t.Context(), "ana@acme.example", created.Secret)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestAuthenticateAppPasswordTouchesLastUsedAtRarely(t *testing.T) {
	t.Parallel()
	env := newAppPasswordFixture(t)
	created := env.create("Phone")
	lastUsed := func() time.Time {
		apw, err := env.mem.Stores().Inbox.GetAppPassword(t.Context(), env.orgA, env.ana.ID, created.AppPassword.ID)
		require.NoError(t, err)
		return apw.LastUsedAt
	}
	assert.True(t, lastUsed().IsZero(), "never used yet")

	authenticate := func() {
		_, err := env.svc.AuthenticateAppPassword(t.Context(), "ana@acme.example", created.Secret)
		require.NoError(t, err)
	}
	authenticate()
	first := lastUsed()
	assert.True(t, first.Equal(env.clock.Now()), "the first authentication records the use")

	env.clock.Advance(time.Minute)
	authenticate()
	assert.True(t, lastUsed().Equal(first), "not on every authentication")

	env.clock.Advance(10 * time.Minute)
	authenticate()
	assert.True(t, lastUsed().After(first), "again once the interval passed")
}
