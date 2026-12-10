package smtpd

import (
	"strings"
	"testing"

	"github.com/emersion/go-sasl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

const mailboxAddress = "ana@acme.test"

// addMailboxLogin registers an app password for address and returns it.
func (f *fakeCore) addMailboxLogin(address string) (appPassword string) {
	appPassword = strings.Repeat("abcdefgh", 4) + "2345"
	f.mu.Lock()
	defer f.mu.Unlock()
	f.principals[authn.MailboxBearer(address, appPassword)] = &corev1.Principal{
		OrgId:              "org_test",
		Kind:               corev1.CredentialKind_CREDENTIAL_KIND_MAILBOX,
		DeviceCredentialId: "apw_test",
		MailboxId:          "mbx_test",
	}
	return appPassword
}

func TestMailboxAuthSucceedsAndSubmits(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	appPassword := harness.core.addMailboxLogin(mailboxAddress)

	client := harness.dialTLS(t)
	require.NoError(t, client.Auth(sasl.NewPlainClient("", mailboxAddress, appPassword)))
	_, err := send(t, client, []string{"to@example.org"}, simpleMessage)
	require.NoError(t, err)

	sub := harness.core.wait(t)
	assert.Equal(t, authn.MailboxBearer(mailboxAddress, appPassword), sub.key,
		"the submission carries the mailbox bearer, so the core applies the From restriction")
}

func TestMailboxAuthRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		user      func(string) string
		pass      func(string) string
		revoke    bool
		coreCalls int
	}{
		{"wrong password", func(u string) string { return u }, func(string) string { return strings.Repeat("a", 36) }, false, 1},
		{"revoked", func(u string) string { return u }, func(p string) string { return p }, true, 1},
		{"malformed password", func(u string) string { return u }, func(string) string { return "short" }, false, 0},
		{"uppercase password", func(u string) string { return u }, strings.ToUpper, false, 0},
		{"unknown address", func(string) string { return "bob@acme.test" }, func(p string) string { return p }, false, 1},
		{"oversized address", func(string) string { return strings.Repeat("a", 300) + "@acme.test" }, func(p string) string { return p }, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			harness := newHarness(t, nil)
			appPassword := harness.core.addMailboxLogin(mailboxAddress)
			if tc.revoke {
				harness.core.mu.Lock()
				delete(harness.core.principals, authn.MailboxBearer(mailboxAddress, appPassword))
				harness.core.mu.Unlock()
			}
			client := harness.dialTLS(t)
			err := client.Auth(sasl.NewPlainClient("", tc.user(mailboxAddress), tc.pass(appPassword)))
			assert.Equal(t, 535, smtpErr(t, err).Code)
			harness.core.mu.Lock()
			assert.Equal(t, tc.coreCalls, harness.core.authCalls)
			harness.core.mu.Unlock()
		})
	}
}

func TestMailboxAuthLockout(t *testing.T) {
	t.Parallel()
	harness := newHarness(t, nil)
	appPassword := harness.core.addMailboxLogin(mailboxAddress)
	wrong := strings.Repeat("a", 36)
	for range 5 {
		c := harness.dialTLS(t)
		assert.Equal(t, 535, smtpErr(t, c.Auth(sasl.NewPlainClient("", mailboxAddress, wrong))).Code)
	}
	locked := harness.dialTLS(t)
	assert.Equal(t, 454, smtpErr(t, locked.Auth(sasl.NewPlainClient("", mailboxAddress, appPassword))).Code,
		"the right password is refused while the client address is locked out")
}

func TestPrincipalIDPrefersTheKey(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "cred_1", principalID(&corev1.Principal{CredentialId: "cred_1", DeviceCredentialId: "apw_1"}))
	assert.Equal(t, "apw_1", principalID(&corev1.Principal{DeviceCredentialId: "apw_1"}))
	assert.Empty(t, principalID(&corev1.Principal{}))
	assert.Empty(t, principalID(nil))
}

func TestLogIdentityNeverNamesAnAppPassword(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []any{"credential_id", "cred_1"}, logIdentity(&corev1.Principal{CredentialId: "cred_1"}))
	assert.Equal(t, []any{"principal_kind", "mailbox"}, logIdentity(&corev1.Principal{DeviceCredentialId: "apw_1", MailboxId: "mbx_1"}))
	assert.Equal(t, []any{"principal_kind", "mailbox"}, logIdentity(nil))
}
