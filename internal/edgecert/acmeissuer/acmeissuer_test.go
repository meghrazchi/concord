package acmeissuer_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/edgecert"
	"github.com/meghrazchi/concord/internal/edgecert/acmeissuer"
	"github.com/meghrazchi/concord/internal/edgecert/acmetest"
)

func newIssuer(t *testing.T, server *acmetest.Server) *acmeissuer.Issuer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	issuer, err := acmeissuer.New(acmeissuer.Config{
		DirectoryURL: server.URL, Email: "ops@concord.example", AccountKey: key, HTTPClient: server.Client(),
		OrderTimeout: 3 * time.Second, // the client retries 429 and 5xx until then
	})
	require.NoError(t, err)
	return issuer
}

func TestObtainIssuesACertificateForExactlyTheHost(t *testing.T) {
	t.Parallel()
	server := acmetest.New(t)
	issuer := newIssuer(t, server)
	var checked []string
	server.CheckChallenge = func(host, token string) bool {
		answer, err := issuer.KeyAuthorization(token)
		checked = append(checked, host)
		return err == nil && answer != ""
	}

	bundle, err := issuer.Obtain(t.Context(), "links.acme.example")
	require.NoError(t, err)
	assert.Equal(t, []string{"links.acme.example"}, checked)
	assert.Equal(t, []string{"links.acme.example"}, server.Hosts())

	block, _ := pem.Decode([]byte(bundle.ChainPEM))
	leaf, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	assert.Equal(t, []string{"links.acme.example"}, leaf.DNSNames)
	assert.True(t, bundle.NotAfter.Equal(leaf.NotAfter))
	assert.Contains(t, bundle.KeyPEM, "PRIVATE KEY")
	assert.Equal(t, 2, countBlocks(bundle.ChainPEM), "the chain carries the CA")

	// The account is registered once; a second order reuses it.
	_, err = issuer.Obtain(t.Context(), "mta-sts.acme.example")
	require.NoError(t, err)
	assert.Equal(t, 2, server.Issued())
}

func countBlocks(text string) int {
	count := 0
	rest := []byte(text)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return count
		}
		count++
	}
}

func TestKeyAuthorizationIsStatelessAndTiedToTheAccountKey(t *testing.T) {
	t.Parallel()
	server := acmetest.New(t)
	first, second := newIssuer(t, server), newIssuer(t, server)
	a, err := first.KeyAuthorization("tok")
	require.NoError(t, err)
	again, err := first.KeyAuthorization("tok")
	require.NoError(t, err)
	other, err := second.KeyAuthorization("tok")
	require.NoError(t, err)
	assert.Equal(t, a, again, "the same account key gives the same answer on every replica")
	assert.NotEqual(t, a, other, "another account key gives another answer")
	assert.Contains(t, a, "tok.")
}

func passChallenge(server *acmetest.Server) {
	server.CheckChallenge = func(string, string) bool { return true }
}

func TestObtainClassifiesFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(*acmetest.Server)
		want  edgecert.FailureClass
	}{
		{"rate limit", func(s *acmetest.Server) { s.RateLimit = true }, edgecert.FailureACMERateLimited},
		{"challenge fails", func(s *acmetest.Server) { s.CheckChallenge = func(string, string) bool { return false } }, edgecert.FailureChallenge},
		{"server down", func(s *acmetest.Server) { s.Unavailable = true }, edgecert.FailureACMEUnavailable},
		{"no http-01 offered", func(s *acmetest.Server) { s.NoHTTP01 = true }, edgecert.FailureACMEUnavailable},
		{"order refused", func(s *acmetest.Server) { s.Reject = "/order" }, edgecert.FailureChallenge},
		{"authorization refused", func(s *acmetest.Server) { s.Reject = "/authz/" }, edgecert.FailureChallenge},
		{"challenge refused", func(s *acmetest.Server) { s.Reject = "/chall/" }, edgecert.FailureChallenge},
		{"account refused", func(s *acmetest.Server) { s.Reject = "/acct" }, edgecert.FailureChallenge},
		{"order poll refused", func(s *acmetest.Server) { passChallenge(s); s.Reject = "/order/" }, edgecert.FailureChallenge},
		{"finalize refused", func(s *acmetest.Server) { passChallenge(s); s.Reject = "/finalize/" }, edgecert.FailureChallenge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := acmetest.New(t)
			tt.setup(server)
			_, err := newIssuer(t, server).Obtain(t.Context(), "links.acme.example")
			var issueErr *edgecert.IssueError
			require.ErrorAs(t, err, &issueErr)
			assert.Equal(t, tt.want, issueErr.Class)
			assert.Zero(t, server.Issued())
			assert.NotContains(t, err.Error(), "too many", "ACME text stays out of the error message")
		})
	}
}

func TestObtainStopsAtTheOrderTimeout(t *testing.T) {
	t.Parallel()
	server := acmetest.New(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	issuer, err := acmeissuer.New(acmeissuer.Config{DirectoryURL: server.URL, AccountKey: key, HTTPClient: server.Client(), OrderTimeout: time.Nanosecond})
	require.NoError(t, err)
	_, err = issuer.Obtain(t.Context(), "links.acme.example")
	var issueErr *edgecert.IssueError
	require.ErrorAs(t, err, &issueErr)
	assert.Equal(t, edgecert.FailureACMEUnavailable, issueErr.Class)
}

func TestNewRequiresADirectoryAndAKey(t *testing.T) {
	t.Parallel()
	_, err := acmeissuer.New(acmeissuer.Config{})
	require.Error(t, err)
}

func TestParseAccountKey(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	sec1, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	for name, block := range map[string]*pem.Block{"pkcs8": {Type: "PRIVATE KEY", Bytes: pkcs8}, "sec1": {Type: "EC PRIVATE KEY", Bytes: sec1}} {
		parsed, err := acmeissuer.ParseAccountKey(string(pem.EncodeToMemory(block)))
		require.NoError(t, err, name)
		assert.NotNil(t, parsed, name)
	}
	_, err = acmeissuer.ParseAccountKey("not pem")
	require.Error(t, err)
	_, err = acmeissuer.ParseAccountKey(string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("junk")})))
	require.Error(t, err)
	_, err = acmeissuer.ParseAccountKey(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("junk")})))
	require.Error(t, err)

	rsaDER := mustRSA(t)
	_, err = acmeissuer.ParseAccountKey(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaDER})))
	require.Error(t, err, "only ECDSA account keys")
}

func TestObtainSkipsAnAuthorizationThatIsAlreadyValid(t *testing.T) {
	t.Parallel()
	server := acmetest.New(t)
	server.PreAuthorized = true
	bundle, err := newIssuer(t, server).Obtain(t.Context(), "links.acme.example")
	require.NoError(t, err)
	assert.NotEmpty(t, bundle.ChainPEM)
}

func TestNewDefaultsTheOrderTimeout(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, err = acmeissuer.New(acmeissuer.Config{DirectoryURL: "https://acme.example/dir", AccountKey: key})
	require.NoError(t, err)
}

func TestKeyAuthorizationRefusesAnUnsupportedAccountKey(t *testing.T) {
	t.Parallel()
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	issuer, err := acmeissuer.New(acmeissuer.Config{DirectoryURL: "https://acme.example/dir", AccountKey: edKey})
	require.NoError(t, err)
	_, err = issuer.KeyAuthorization("tok")
	require.Error(t, err)
}
