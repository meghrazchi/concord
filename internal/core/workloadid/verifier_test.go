package workloadid_test

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/workloadid"
)

// verifierFor returns a verifier of tokens signed by trusted, as the cluster
// publishes them, at testNow.
func verifierFor(t *testing.T, trusted ...signer) *workloadid.Verifier {
	t.Helper()
	cluster := newFakeCluster(t, trusted...)
	return newVerifier(t, cluster)
}

func newVerifier(t *testing.T, cluster *fakeCluster) *workloadid.Verifier {
	t.Helper()
	keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{
		APIURL: cluster.URL, Issuer: testIssuer, HTTPClient: cluster.Client(), Now: func() time.Time { return testNow },
	})
	require.NoError(t, err)
	verifier, err := workloadid.NewVerifier(keys, workloadid.VerifierConfig{
		Issuer: testIssuer, Audience: testAudience, Now: func() time.Time { return testNow },
	})
	require.NoError(t, err)
	return verifier
}

func TestVerifyAcceptsAValidToken(t *testing.T) {
	t.Parallel()
	rsaSigner, ecSigner := newRSASigner(t, "rsa-1"), newECSigner(t, "ec-1")
	verifier := verifierFor(t, rsaSigner, ecSigner)

	tests := []struct {
		name  string
		token string
	}{
		{name: "RS256", token: rsaSigner.token(t, tokenSpec{})},
		{name: "ES256", token: ecSigner.token(t, tokenSpec{})},
		{name: "expired by less than the leeway", token: rsaSigner.token(t, tokenSpec{expiresIn: -20 * time.Second})},
		{name: "not yet valid by less than the leeway", token: rsaSigner.token(t, tokenSpec{notBefore: 20 * time.Second})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			identity, err := verifier.Verify(t.Context(), tt.token)

			require.NoError(t, err)
			assert.Equal(t, workloadid.Identity{Namespace: testNamespace, ServiceAccount: "concord-api"}, identity)
			assert.Equal(t, "spiffe://cluster.local/ns/concord/sa/concord-api", identity.SPIFFEID(testDomain))
			assert.Equal(t, workloadid.API, identity.Workload())
		})
	}
}

func TestVerifyRefusesAnInvalidToken(t *testing.T) {
	t.Parallel()
	trusted, attacker := newRSASigner(t, "key-1"), newRSASigner(t, "key-1")
	verifier := verifierFor(t, trusted)
	unknownKeyID := "rotated-away"
	noKeyID := ""

	tests := []struct {
		name    string
		token   string
		wantErr error
	}{
		{name: "expired", token: trusted.token(t, tokenSpec{expiresIn: -time.Minute}), wantErr: workloadid.ErrInvalidToken},
		{name: "not yet valid", token: trusted.token(t, tokenSpec{notBefore: 5 * time.Minute}), wantErr: workloadid.ErrInvalidToken},
		{name: "wrong audience", token: trusted.token(t, tokenSpec{audience: "https://kubernetes.default.svc"}), wantErr: workloadid.ErrInvalidToken},
		{name: "wrong issuer", token: trusted.token(t, tokenSpec{issuer: "https://other.example"}), wantErr: workloadid.ErrInvalidToken},
		{name: "bad signature (another key with the same ID)", token: attacker.token(t, tokenSpec{}), wantErr: workloadid.ErrInvalidToken},
		{name: "unknown key ID", token: trusted.token(t, tokenSpec{keyID: &unknownKeyID}), wantErr: workloadid.ErrUnknownKey},
		{name: "no key ID", token: trusted.token(t, tokenSpec{keyID: &noKeyID}), wantErr: workloadid.ErrUnknownKey},
		{name: "no Kubernetes claims", token: trusted.token(t, tokenSpec{omitKubernetes: true}), wantErr: workloadid.ErrInvalidToken},
		{name: "subject of another service account", token: trusted.token(t, tokenSpec{subject: "system:serviceaccount:concord:concord-worker"}), wantErr: workloadid.ErrInvalidToken},
		{name: "service account name with a separator", token: trusted.token(t, tokenSpec{serviceAccount: "a:b"}), wantErr: workloadid.ErrInvalidToken},
		{name: "not a token", token: "not-a-jwt", wantErr: workloadid.ErrInvalidToken},
		{name: "empty", token: "", wantErr: workloadid.ErrInvalidToken},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			identity, err := verifier.Verify(t.Context(), tt.token)

			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, workloadid.Identity{}, identity)
		})
	}
}

func TestVerifyRefusesTokensWithoutAnExpiry(t *testing.T) {
	t.Parallel()
	trusted := newRSASigner(t, "key-1")
	verifier := verifierFor(t, trusted)
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": testIssuer, "aud": []string{testAudience}, "sub": "system:serviceaccount:concord:concord-api",
		"kubernetes.io": map[string]any{"namespace": "concord", "serviceaccount": map[string]string{"name": "concord-api"}},
	})
	token.Header["kid"] = "key-1"
	signed, err := token.SignedString(trusted.key)
	require.NoError(t, err)

	_, err = verifier.Verify(t.Context(), signed)

	assert.ErrorIs(t, err, workloadid.ErrInvalidToken)
}

func TestVerifyRefusesUnsupportedAlgorithms(t *testing.T) {
	t.Parallel()
	trusted := newRSASigner(t, "key-1")
	verifier := verifierFor(t, trusted)
	claims := jwt.MapClaims{
		"iss": testIssuer, "aud": []string{testAudience}, "sub": "system:serviceaccount:concord:concord-api",
		"exp":           testNow.Add(time.Minute).Unix(),
		"kubernetes.io": map[string]any{"namespace": "concord", "serviceaccount": map[string]string{"name": "concord-api"}},
	}
	tests := []struct {
		name   string
		method jwt.SigningMethod
		key    any
	}{
		{name: "none", method: jwt.SigningMethodNone, key: jwt.UnsafeAllowNoneSignatureType},
		{name: "HS256", method: jwt.SigningMethodHS256, key: []byte("secret")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			token := jwt.NewWithClaims(tt.method, claims)
			token.Header["kid"] = "key-1"
			signed, err := token.SignedString(tt.key)
			require.NoError(t, err)

			_, err = verifier.Verify(t.Context(), signed)

			assert.ErrorIs(t, err, workloadid.ErrInvalidToken)
		})
	}
}

func TestVerifyReportsUnavailableKeysApart(t *testing.T) {
	t.Parallel()
	trusted := newRSASigner(t, "key-1")
	cluster := newFakeCluster(t, trusted)
	cluster.setFailing(true)

	_, err := newVerifier(t, cluster).Verify(t.Context(), trusted.token(t, tokenSpec{}))

	require.ErrorIs(t, err, workloadid.ErrKeysUnavailable)
	assert.NotErrorIs(t, err, workloadid.ErrInvalidToken, "an outage is not the caller's fault")
}

func TestNewVerifierRequiresItsParts(t *testing.T) {
	t.Parallel()
	keys, err := workloadid.NewRemoteKeys(workloadid.RemoteKeysConfig{APIURL: "https://k", Issuer: testIssuer, HTTPClient: newFakeCluster(t).Client()})
	require.NoError(t, err)

	tests := []struct {
		name   string
		source workloadid.KeySource
		cfg    workloadid.VerifierConfig
	}{
		{name: "no key source", cfg: workloadid.VerifierConfig{Issuer: testIssuer, Audience: testAudience}},
		{name: "no issuer", source: keys, cfg: workloadid.VerifierConfig{Audience: testAudience}},
		{name: "no audience", source: keys, cfg: workloadid.VerifierConfig{Issuer: testIssuer}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := workloadid.NewVerifier(tt.source, tt.cfg)

			assert.Error(t, err)
		})
	}
}
