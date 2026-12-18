package app

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
)

type fakeSender struct {
	got *message.SendRequest
	p   model.Principal
	err error
}

func (f *fakeSender) SendMessage(ctx context.Context, req *message.SendRequest) (message.Result, error) {
	f.got = req
	f.p, _ = rpc.RequirePrincipal(ctx)
	return message.Result{}, f.err
}

// TestPlatformMailerUsesTheMessagePath checks identity mail is a normal
// transactional send of the platform organization, so the policy runs.
func TestPlatformMailerUsesTheMessagePath(t *testing.T) {
	t.Parallel()
	s := &fakeSender{}
	m := platformMailer{send: s, org: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", from: "no-reply@concord.test"}
	require.NoError(t, m.Send(t.Context(), identity.Mail{To: "a@example.com", Subject: "S", Text: "T", IdempotencyKey: "k"}))
	assert.Equal(t, model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"), s.p.OrgID)
	assert.Equal(t, []model.Scope{model.ScopeSendTx}, s.p.Scopes, "only the transactional send scope")
	assert.Equal(t, model.StreamTransactional, s.got.Stream)
	assert.Equal(t, "no-reply@concord.test", s.got.From)
	assert.Equal(t, []string{"a@example.com"}, s.got.To)
	assert.Equal(t, "k", s.got.IdempotencyKey)

	s.err = model.ErrUnavailable
	require.ErrorIs(t, m.Send(t.Context(), identity.Mail{To: "a@example.com"}), model.ErrUnavailable)
}

type sessionsByOrg struct{ err error }

func (s sessionsByOrg) SessionPrincipal(_ context.Context, _ string, org model.OrgID) (model.Principal, error) {
	return model.Principal{OrgID: org, Kind: model.CredentialSession}, s.err
}

type organizationsByID map[model.OrgID]model.Organization

func (o organizationsByID) GetOrganization(_ context.Context, id model.OrgID) (model.Organization, error) {
	org, ok := o[id]
	if !ok {
		return model.Organization{}, model.ErrNotFound
	}
	return org, nil
}

// TestSessionsRefuseLockedOrganizations checks a console session is refused
// for the organizations a key is refused for, with the same answer.
func TestSessionsRefuseLockedOrganizations(t *testing.T) {
	t.Parallel()
	orgs := organizationsByID{
		"org_active":    {ID: "org_active"},
		"org_suspended": {ID: "org_suspended", SuspendedAt: time.Now()},
		"org_tier":      {ID: "org_tier", TrustTier: model.TrustSuspended},
		"org_deleting":  {ID: "org_deleting", DeletedAt: time.Now()},
	}
	tests := []struct {
		name    string
		org     model.OrgID
		inner   error
		wantErr error
	}{
		{"active organization", "org_active", nil, nil},
		{"suspended organization", "org_suspended", nil, model.ErrUnauthenticated},
		{"suspended trust tier", "org_tier", nil, model.ErrUnauthenticated},
		{"pending deletion", "org_deleting", nil, model.ErrUnauthenticated},
		{"unknown organization", "org_gone", nil, model.ErrUnauthenticated},
		{"the session is refused first", "org_active", model.ErrUnauthenticated, model.ErrUnauthenticated},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sessions := usableOrganizationSessions{sessions: sessionsByOrg{err: tc.inner}, orgs: orgs}
			p, err := sessions.SessionPrincipal(t.Context(), "cses_x", tc.org)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.org, p.OrgID)
		})
	}
}
