package oauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestConsentFollowsTheOrganizationsSignInRules(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	client := fix.register(t)
	fix.sessions.refused = map[model.OrgID]error{fix.orgA: model.ErrPermissionDenied}
	token := "sess-" + fix.ann.Email

	consent, err := fix.svc.StartAuthorization(t.Context(), fix.c, token, authReq(client, string(model.ScopeSendTx)))
	require.NoError(t, err)
	assert.Empty(t, consent.Orgs)

	_, err = fix.svc.Authorize(t.Context(), fix.c, token, Decision{
		Request: authReq(client, string(model.ScopeSendTx)), OrgID: string(fix.orgA), Scopes: []string{string(model.ScopeSendTx)},
	})
	require.ErrorContains(t, err, "sign-in rules")
}

func TestASingleSignOnSessionSeesOnlyItsOrganizationsGrants(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	client := fix.register(t)
	fix.code(t, client, fix.ann, fix.orgA, model.ScopeSendTx)
	token := "sess-" + fix.ann.Email
	grants, err := fix.svc.ListGrants(t.Context(), token)
	require.NoError(t, err)
	require.Len(t, grants, 1)

	bound := fix.sessions.all[token]
	bound.Session.SSOOrgID = fix.orgB
	fix.sessions.all[token] = bound
	others, err := fix.svc.ListGrants(t.Context(), token)
	require.NoError(t, err)
	assert.Empty(t, others)
	require.ErrorIs(t, fix.svc.RevokeGrant(t.Context(), fix.c, token, string(grants[0].ID)), model.ErrNotFound)
}
