package inbox_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// downPurgeStore fails every purge-record call with ErrUnavailable.
type downPurgeStore struct{ ports.OrganizationPurgeStore }

func (downPurgeStore) ListPurgedOrganizations(context.Context, int) ([]model.OrgID, error) {
	return nil, model.ErrUnavailable
}

func (downPurgeStore) CompleteOrganizationCleanup(context.Context, model.OrgID) (bool, error) {
	return false, model.ErrUnavailable
}

func TestPurgedOrganizationCleanup(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	ctx := t.Context()
	stores := env.mem.Stores()

	pending, err := env.svc.ListPurgedOrganizations(ctx)
	require.NoError(t, err)
	assert.Empty(t, pending)

	deletedAt := env.clock.Now()
	_, err = stores.Organizations.MarkOrganizationDeleted(ctx, env.orgA, deletedAt)
	require.NoError(t, err)
	purged, err := stores.OrganizationPurge.PurgeOrganization(ctx, env.orgA, deletedAt)
	require.NoError(t, err)
	require.True(t, purged)

	pending, err = env.svc.ListPurgedOrganizations(ctx)
	require.NoError(t, err)
	assert.Equal(t, []model.OrgID{env.orgA}, pending)

	done, err := env.svc.CompleteOrganizationCleanup(ctx, " "+string(env.orgA)+" ")
	require.NoError(t, err)
	assert.True(t, done)
	done, err = env.svc.CompleteOrganizationCleanup(ctx, string(env.orgA))
	require.NoError(t, err)
	assert.False(t, done, "a repeat changes nothing")
	done, err = env.svc.CompleteOrganizationCleanup(ctx, string(env.orgB))
	require.NoError(t, err)
	assert.False(t, done, "an organization that was never purged has nothing pending")

	_, err = env.svc.CompleteOrganizationCleanup(ctx, "nope")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestPurgedOrganizationCleanupReportsAnUnavailableStore(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	deps := env.deps
	deps.OrganizationPurge = downPurgeStore{env.mem.Stores().OrganizationPurge}
	svc, err := inbox.New(deps)
	require.NoError(t, err)

	_, err = svc.ListPurgedOrganizations(t.Context())
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = svc.CompleteOrganizationCleanup(t.Context(), string(env.orgA))
	require.ErrorIs(t, err, model.ErrUnavailable)
}
