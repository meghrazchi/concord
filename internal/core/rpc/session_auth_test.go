package rpc

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const sessionTestConsoleToken = "console-service-token-0123456789abcdef"

// fakeSessions knows one live session of a user who is a developer in
// org_one and a marketer in org_two.
type fakeSessions struct{}

func (fakeSessions) SessionPrincipal(_ context.Context, token string, org model.OrgID) (model.Principal, error) {
	if token != "cses_live" {
		return model.Principal{}, model.ErrUnauthenticated
	}
	roles := map[model.OrgID]model.Role{"org_one": model.RoleDeveloper, "org_two": model.RoleMarketer}
	role, ok := roles[org]
	if !ok {
		return model.Principal{}, model.ErrNotFound
	}
	return model.Membership{OrgID: org, UserID: "usr_member", Role: role}.Principal(), nil
}

type fakeKeys struct{ calls int }

func (f *fakeKeys) Authenticate(context.Context, string) (model.Principal, error) {
	f.calls++
	return model.Principal{OrgID: "org_key", Kind: model.CredentialLive}, nil
}

func sessionInterceptor(t *testing.T) authInterceptor {
	t.Helper()
	console, err := NewServiceToken(ConsoleService, sessionTestConsoleToken)
	require.NoError(t, err)
	return authInterceptor{auth: &fakeKeys{}, sessions: fakeSessions{}, console: console}
}

func sessionHeader(bearer, session, org string) http.Header {
	h := http.Header{}
	authn.SetBearerToken(h, bearer)
	if session != "" {
		h.Set(authn.SessionHeader, session)
	}
	if org != "" {
		h.Set(authn.OrgHeader, org)
	}
	return h
}

func TestSessionAuthentication(t *testing.T) {
	t.Parallel()
	const procedure = corev1connect.DomainServiceListDomainsProcedure
	tests := []struct {
		name       string
		procedure  string
		header     http.Header
		wantReason reason.Reason
		wantOrg    model.OrgID
		wantScopes bool
	}{
		{
			name: "developer session in its organization", procedure: procedure,
			header: sessionHeader(sessionTestConsoleToken, "cses_live", "org_one"), wantOrg: "org_one", wantScopes: true,
		},
		{
			name: "the organization is the one the membership names", procedure: procedure,
			header: sessionHeader(sessionTestConsoleToken, "cses_live", "org_two"), wantOrg: "org_two", wantScopes: true,
		},
		{
			name: "expired or revoked session", procedure: procedure,
			header: sessionHeader(sessionTestConsoleToken, "cses_dead", "org_one"), wantReason: reason.Unauthenticated,
		},
		{
			name: "not a member of the organization", procedure: procedure,
			header: sessionHeader(sessionTestConsoleToken, "cses_live", "org_other"), wantReason: reason.NotFound,
		},
		{
			name: "a tenant key cannot forward a session", procedure: procedure,
			header: sessionHeader("concord_live_abcdefghijkl_secret", "cses_live", "org_one"), wantReason: reason.Unauthenticated,
		},
		{
			name: "a session is never a bearer", procedure: procedure,
			header: sessionHeader("cses_live", "", "org_one"), wantOrg: "org_key",
		},
		{
			name: "mailbox-only procedures refuse sessions", procedure: corev1connect.MessageServiceSubmitMessageProcedure,
			header: sessionHeader(sessionTestConsoleToken, "cses_live", "org_one"), wantReason: reason.Unauthenticated,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			interceptor := sessionInterceptor(t)
			ctx, err := interceptor.authenticate(t.Context(), tc.procedure, tc.header)
			if tc.wantReason != "" {
				require.Error(t, err)
				got, _, _ := reason.FromError(err)
				assert.Equal(t, tc.wantReason, got)
				return
			}
			require.NoError(t, err)
			principal, ok := PrincipalFrom(ctx)
			require.True(t, ok)
			assert.Equal(t, tc.wantOrg, principal.OrgID)
			if tc.wantScopes {
				assert.Equal(t, model.CredentialSession, principal.Kind)
				assert.Equal(t, "usr_member", principal.ActorID(), "the member is the actor")
				assert.Empty(t, principal.CredentialID)
			}
		})
	}
}

func TestSessionRoleScopesAreTheRolesScopes(t *testing.T) {
	t.Parallel()
	interceptor := sessionInterceptor(t)
	const procedure = corev1connect.DomainServiceListDomainsProcedure
	developer, err := interceptor.authenticate(t.Context(), procedure, sessionHeader(sessionTestConsoleToken, "cses_live", "org_one"))
	require.NoError(t, err)
	marketer, err := interceptor.authenticate(t.Context(), procedure, sessionHeader(sessionTestConsoleToken, "cses_live", "org_two"))
	require.NoError(t, err)

	_, err = RequirePrincipal(developer, model.ScopeDNSWrite)
	require.NoError(t, err, "a developer manages domains")
	_, err = RequirePrincipal(marketer, model.ScopeDNSWrite)
	require.ErrorIs(t, err, model.ErrPermissionDenied, "a marketer does not")
}

func TestSessionsOffRefuseTheHeader(t *testing.T) {
	t.Parallel()
	keys := &fakeKeys{}
	interceptor := authInterceptor{auth: keys}
	_, err := interceptor.authenticate(t.Context(), corev1connect.DomainServiceListDomainsProcedure,
		sessionHeader(sessionTestConsoleToken, "cses_live", "org_one"))
	require.Error(t, err)
	assert.Zero(t, keys.calls, "a forwarded session never falls back to key authentication")
}
