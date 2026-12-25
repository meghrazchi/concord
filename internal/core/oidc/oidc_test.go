package oidc_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/oidc"
	"github.com/meghrazchi/concord/internal/core/oidc/oidctest"
	"github.com/meghrazchi/concord/internal/core/ports"
)

const verifier = "verifier-verifier-verifier-verifier-verifier"

func challenge() string { return "fD3GLJ_KzCDB0w6uDOSFNNdflrHwtv8Cizh6P5pJkfQ" }

func setup(t *testing.T) (*oidctest.Provider, ports.OIDCClient) {
	t.Helper()
	idp := oidctest.New(t)
	return idp, ports.OIDCClient{
		Issuer: idp.Issuer, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret,
		RedirectURL: "https://console.example.com/console/v1/sso/callback",
	}
}

func TestAuthorizationURLAsksForACodeWithPKCE(t *testing.T) {
	t.Parallel()
	_, client := setup(t)
	got, err := oidc.New(oidc.Config{AllowInsecure: true}).AuthorizationURL(t.Context(), client,
		ports.OIDCAuthRequest{State: "st", Nonce: "no", CodeChallenge: "ch"})
	require.NoError(t, err)
	for _, part := range []string{"response_type=code", "state=st", "nonce=no", "code_challenge=ch", "code_challenge_method=S256", "scope=openid+email"} {
		assert.Contains(t, got, part)
	}
}

func TestExchangeVerifiesTheToken(t *testing.T) {
	t.Parallel()
	past := time.Now().Add(-time.Hour).Unix()
	tests := []struct {
		name   string
		claims map[string]any
		wantOK bool
	}{
		{name: "good", claims: map[string]any{"email": "ada@example.com", "amr": []string{"mfa"}}, wantOK: true},
		{name: "expired", claims: map[string]any{"exp": past}},
		{name: "other audience", claims: map[string]any{"aud": "someone-else"}},
		{name: "other issuer", claims: map[string]any{"iss": "https://evil.example"}},
		{name: "other authorized party", claims: map[string]any{"azp": "someone-else"}},
		{name: "old issue time", claims: map[string]any{"iat": past}},
		{name: "no subject", claims: map[string]any{"sub": nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			idp, client := setup(t)
			driver := oidc.New(oidc.Config{AllowInsecure: true})
			target, err := driver.AuthorizationURL(t.Context(), client, ports.OIDCAuthRequest{State: "s", Nonce: "n", CodeChallenge: challenge()})
			require.NoError(t, err)
			code, _ := idp.Authorize(t, target, tt.claims)
			got, err := driver.Exchange(t.Context(), client, code, verifier)
			if !tt.wantOK {
				require.ErrorIs(t, err, model.ErrUnauthenticated)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "ada@example.com", got.Email)
			assert.Equal(t, "n", got.Nonce)
			assert.True(t, got.MultiFactor)
			assert.False(t, got.EmailUnverified)
		})
	}
}

func TestExchangeRefusesAWrongVerifier(t *testing.T) {
	t.Parallel()
	idp, client := setup(t)
	driver := oidc.New(oidc.Config{AllowInsecure: true})
	target, err := driver.AuthorizationURL(t.Context(), client, ports.OIDCAuthRequest{State: "s", Nonce: "n", CodeChallenge: challenge()})
	require.NoError(t, err)
	code, _ := idp.Authorize(t, target, nil)
	_, err = driver.Exchange(t.Context(), client, code, "another-verifier-another-verifier-another-v")
	require.ErrorIs(t, err, model.ErrUnauthenticated)
}

func TestPrivateAndPlaintextProvidersAreRefused(t *testing.T) {
	t.Parallel()
	_, client := setup(t)
	_, err := oidc.New(oidc.Config{}).AuthorizationURL(t.Context(), client, ports.OIDCAuthRequest{})
	require.ErrorIs(t, err, model.ErrUnavailable)
}
