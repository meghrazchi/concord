package mailstoretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// runSecrets checks that an account's secrets are applied and replaced, and
// that a listing returns the digest of the set, never the secrets.
func runSecrets(t *testing.T, h Harness) {
	t.Helper()
	store, _ := h(t)
	ctx := t.Context()
	first := "$app$apw_1$$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$aGFzaA"
	second := "$app$apw_2$$argon2id$v=19$m=19456,t=2,p=1$b3RoZXJzYWx0b3Ro$b3RoZXI"
	require.NoError(t, store.Create(ctx, mailstore.Principal{Kind: mailstore.KindDomain, Name: "example.com", Ref: "dom_1"}))
	account := mailstore.Principal{
		Kind: mailstore.KindAccount, Name: "ana@example.com", Ref: "mbx_1", Emails: []string{"ana@example.com"},
		QuotaBytes: 1 << 30, Login: true, Secrets: []string{second, first},
	}
	require.NoError(t, store.Create(ctx, account))

	account.Normalize()
	listed := listAccount(t, store)
	assert.Equal(t, "mbx_1", listed.Ref, "the digest does not disturb the reference")
	assert.Equal(t, account.SecretsDigest, listed.SecretsDigest)
	assert.Empty(t, listed.Secrets, "secrets are never read back")
	assert.True(t, account.Equal(&listed), "a converged account compares equal")

	account.Secrets = []string{first}
	account.Normalize()
	require.NoError(t, store.Update(ctx, account))
	changed := listAccount(t, store)
	assert.Equal(t, account.SecretsDigest, changed.SecretsDigest)
	assert.NotEqual(t, listed.SecretsDigest, changed.SecretsDigest, "a different set is a different digest")

	account.Secrets, account.SecretsDigest = nil, ""
	require.NoError(t, store.Update(ctx, account))
	cleared := listAccount(t, store)
	assert.Empty(t, cleared.SecretsDigest, "removing the last secret clears the digest")
	assert.Equal(t, "mbx_1", cleared.Ref)
}

func listAccount(t *testing.T, store mailstore.Store) mailstore.Principal {
	t.Helper()
	all, err := store.List(t.Context())
	require.NoError(t, err)
	for i := range all {
		if all[i].Kind == mailstore.KindAccount {
			return all[i]
		}
	}
	require.FailNow(t, "the account is missing")
	return mailstore.Principal{}
}
