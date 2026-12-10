package reconcile_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/reconcile"
)

const (
	phoneHash  = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"
	laptopHash = "$argon2id$v=19$m=19456,t=2,p=1$b3RoZXJzYWx0b3RoZXI$b3RoZXJoYXNob3RoZXJoYXNob3RoZXJoYXNob3Ro"
)

// setAppPasswords sets the active app passwords of a mailbox of dom_a.
func (f *fakeSync) setAppPasswords(mailboxID string, hashes ...*corev1.AppPasswordHash) {
	f.mu.Lock()
	defer f.mu.Unlock()
	const domainID = "dom_a"
	if f.appPasswords[domainID] == nil {
		f.appPasswords[domainID] = map[string][]*corev1.AppPasswordHash{}
	}
	f.appPasswords[domainID][mailboxID] = hashes
}

func TestAppPasswordsBecomeAccountSecrets(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setAppPasswords("mbx_1",
		&corev1.AppPasswordHash{Id: "apw_phone", SecretHash: phoneHash},
		&corev1.AppPasswordHash{Id: "apw_laptop", SecretHash: laptopHash})
	syncServer.setAppPasswords("mbx_2", &corev1.AppPasswordHash{Id: "apw_old", SecretHash: phoneHash}) // inactive mailbox
	env := newEnv(t, syncServer, reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))

	ana := env.get(t, mailstore.KindAccount, "ana@a.test")
	assert.ElementsMatch(t, []string{"$app$apw_phone$" + phoneHash, "$app$apw_laptop$" + laptopHash}, ana.Secrets,
		"each active app password is a secret of the account: $app$<id>$<PHC hash>")
	assert.NotEmpty(t, ana.SecretsDigest)
	assert.Empty(t, env.get(t, mailstore.KindAccount, "bo@a.test").Secrets, "a mailbox without app passwords has no secrets")
	assert.Empty(t, env.get(t, mailstore.KindAccount, "old@a.test").Secrets, "an inactive mailbox cannot log in at all")

	calls := env.store.Calls()
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, calls, env.store.Calls(), "a converged pass changes nothing, though the server never lists secrets back")
}

func TestRevokedAppPasswordIsRemovedAtTheNextPass(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setAppPasswords("mbx_1",
		&corev1.AppPasswordHash{Id: "apw_phone", SecretHash: phoneHash},
		&corev1.AppPasswordHash{Id: "apw_laptop", SecretHash: laptopHash})
	env := newEnv(t, syncServer, reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))

	syncServer.setAppPasswords("mbx_1", &corev1.AppPasswordHash{Id: "apw_laptop", SecretHash: laptopHash})
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, []string{"$app$apw_laptop$" + laptopHash}, env.get(t, mailstore.KindAccount, "ana@a.test").Secrets)

	syncServer.setAppPasswords("mbx_1") // the last one revoked
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Empty(t, env.get(t, mailstore.KindAccount, "ana@a.test").Secrets)

	syncServer.setAppPasswords("mbx_1", &corev1.AppPasswordHash{Id: "apw_new", SecretHash: phoneHash})
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, []string{"$app$apw_new$" + phoneHash}, env.get(t, mailstore.KindAccount, "ana@a.test").Secrets, "and a new one is added")
}

func TestAppPasswordsOfAFailedReadAreNotApplied(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setAppPasswords("mbx_1", &corev1.AppPasswordHash{Id: "apw_phone", SecretHash: phoneHash})
	env := newEnv(t, syncServer, reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))

	syncServer.setAppPasswords("mbx_1")
	syncServer.failOn["mailboxes:dom_b"] = assert.AnError
	require.Error(t, env.r.Pass(t.Context()))
	assert.NotEmpty(t, env.get(t, mailstore.KindAccount, "ana@a.test").Secrets, "a partial read never removes a secret")
}

func TestIncompleteAppPasswordHashesAreSkipped(t *testing.T) {
	t.Parallel()
	syncServer := world()
	syncServer.setAppPasswords("mbx_1",
		&corev1.AppPasswordHash{Id: "", SecretHash: phoneHash},
		&corev1.AppPasswordHash{Id: "apw_nohash"},
		&corev1.AppPasswordHash{Id: "apw_ok", SecretHash: laptopHash})
	env := newEnv(t, syncServer, reconcile.Options{})
	require.NoError(t, env.r.Pass(t.Context()))
	assert.Equal(t, []string{"$app$apw_ok$" + laptopHash}, env.get(t, mailstore.KindAccount, "ana@a.test").Secrets)
}
