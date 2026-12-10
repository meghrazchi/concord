package stalwart_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// TestAccountOrganizationRidesInTheDescription: the organization of an
// account is stored with it, so the reconciler can erase the mailbox's search
// documents after the core has forgotten the mailbox; an account stored
// before the field existed lists with no organization.
func TestAccountOrganizationRidesInTheDescription(t *testing.T) {
	t.Parallel()
	fake, srv := newFake(t)
	store := newStore(t, srv, "admin")
	account := mailstore.Principal{
		Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1", OrgID: "org_1", Emails: []string{"ana@example.com"}, Login: true,
		Secrets: []string{"$app$apw_1$hash"},
	}
	require.NoError(t, store.Create(t.Context(), account))
	account.Normalize()
	fake.mu.Lock()
	sent := fake.principals["ana@example.com"]
	fake.mu.Unlock()
	assert.Equal(t, "concord-managed:mbx_1 org=org_1 secrets="+account.SecretsDigest, sent["description"])

	listed, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "mbx_1", listed[0].Ref)
	assert.Equal(t, "org_1", listed[0].OrgID)
	assert.Equal(t, account.SecretsDigest, listed[0].SecretsDigest)

	legacy := mailstore.Principal{Kind: mailstore.KindAccount, Name: "old@example.com", Ref: "mbx_2"}
	require.NoError(t, store.Create(t.Context(), legacy))
	fake.mu.Lock()
	fake.principals["old@example.com"]["description"] = "concord-managed:mbx_2"
	fake.mu.Unlock()
	listed, err = store.List(t.Context())
	require.NoError(t, err)
	for _, principal := range listed {
		if principal.Name == "old@example.com" {
			assert.Equal(t, "mbx_2", principal.Ref)
			assert.Empty(t, principal.OrgID)
		}
	}
}

func TestTombstoneIsMarkedInTheDescription(t *testing.T) {
	t.Parallel()
	fake, srv := newFake(t)
	store := newStore(t, srv, "admin")
	tomb := mailstore.Principal{Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1", OrgID: "org_1", PendingErase: true}
	require.NoError(t, store.Create(t.Context(), tomb))
	fake.mu.Lock()
	sent := fake.principals["ana@example.com"]
	fake.mu.Unlock()
	assert.Equal(t, "concord-managed:mbx_1 org=org_1 pending-erase", sent["description"])
	assert.Empty(t, sent["secrets"])
	assert.Empty(t, sent["emails"])

	listed, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.True(t, listed[0].PendingErase)
	assert.Equal(t, "mbx_1", listed[0].Ref)
	assert.Equal(t, "org_1", listed[0].OrgID)
	assert.False(t, listed[0].Login)
}

func TestAccountSecretsOnTheWire(t *testing.T) {
	t.Parallel()
	fake, srv := newFake(t)
	store := newStore(t, srv, "admin")
	secret := "$app$apw_1$$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$aGFzaA"
	account := mailstore.Principal{
		Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1", Emails: []string{"ana@example.com"},
		Login: true, Secrets: []string{secret},
	}
	require.NoError(t, store.Create(t.Context(), account))

	account.Normalize()
	fake.mu.Lock()
	sent := fake.principals["ana@example.com"]
	fake.mu.Unlock()
	assert.Equal(t, []any{secret}, sent["secrets"], "the verifiers are sent as the account's secrets")
	assert.Equal(t, "concord-managed:mbx_1 secrets="+account.SecretsDigest, sent["description"],
		"the digest rides in the description, because the API does not list secrets")

	account.Secrets = nil
	account.SecretsDigest = ""
	require.NoError(t, store.Update(t.Context(), account))
	fake.mu.Lock()
	sent = fake.principals["ana@example.com"]
	fake.mu.Unlock()
	assert.Equal(t, []any{}, sent["secrets"], "an update with none replaces the list with an empty one")
	assert.Equal(t, "concord-managed:mbx_1", sent["description"])
}
