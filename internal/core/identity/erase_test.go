package identity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestEraseAccountRefusals(t *testing.T) {
	t.Parallel()
	rig := newFixture(t)
	ctx := t.Context()
	tok, _ := rig.signup(t, "ana@example.com")

	require.ErrorIs(t, rig.svc.EraseAccount(ctx, rig.c, "nonsense", "ana@example.com", testPassword), model.ErrUnauthenticated)
	require.ErrorIs(t, rig.svc.EraseAccount(ctx, rig.c, tok, "bob@example.com", testPassword), model.ErrInvalid)
	require.Error(t, rig.svc.EraseAccount(ctx, rig.c, tok, "ana@example.com", "not the password at all"))

	rig.org(t, tok, "acme")
	require.ErrorIs(t, rig.svc.EraseAccount(ctx, rig.c, tok, "ana@example.com", testPassword), model.ErrConflict,
		"the only owner of an organization cannot leave it ownerless")
	_, err := rig.svc.Authenticate(ctx, tok)
	require.NoError(t, err, "a refused erasure changes nothing")
}

func TestEraseAccount(t *testing.T) {
	t.Parallel()
	rig := newFixture(t)
	ctx := t.Context()
	owner, _ := rig.signup(t, "owner@example.com")
	org := rig.org(t, owner, "acme")
	member, user := rig.join(t, owner, org, "ana@example.com", model.RoleAdmin)

	require.NoError(t, rig.svc.EraseAccount(ctx, rig.c, member, "ANA@example.com", testPassword))

	_, err := rig.svc.Authenticate(ctx, member)
	require.ErrorIs(t, err, model.ErrUnauthenticated, "every session ends")
	_, err = rig.svc.Login(ctx, rig.c, "ana@example.com", testPassword)
	require.Error(t, err, "the account cannot be used again")
	members, err := rig.mem.Stores().Audit.ListAudit(ctx, org, model.AuditFilter{Action: "identity.account_erase"}, model.PageRequest{Size: 10})
	require.NoError(t, err)
	require.Len(t, members.Items, 1)
	assert.Equal(t, string(user.ID), members.Items[0].ActorID)

	// The address is free again.
	_, again := rig.signup(t, "ana@example.com")
	assert.NotEqual(t, user.ID, again.ID)
}
