package stalwart_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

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
