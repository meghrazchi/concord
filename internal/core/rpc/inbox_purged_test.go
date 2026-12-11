package rpc_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestPurgedOrganizationCleanupEndToEnd(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t)
	ctx := t.Context()
	stores := clients.store.Stores()

	listed, err := clients.sync.ListPurgedOrganizations(ctx, bearer(inboxToken, &corev1.ListPurgedOrganizationsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, listed.Msg.GetOrgIds(), "nothing is purged yet")

	deletedAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	_, err = stores.Organizations.MarkOrganizationDeleted(ctx, model.OrgID(clients.org), deletedAt)
	require.NoError(t, err)
	purged, err := stores.OrganizationPurge.PurgeOrganization(ctx, model.OrgID(clients.org), deletedAt)
	require.NoError(t, err)
	require.True(t, purged)

	listed, err = clients.sync.ListPurgedOrganizations(ctx, bearer(inboxToken, &corev1.ListPurgedOrganizationsRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []string{clients.org}, listed.Msg.GetOrgIds())

	done, err := clients.sync.CompleteOrganizationCleanup(ctx, bearer(inboxToken, &corev1.CompleteOrganizationCleanupRequest{OrgId: clients.org}))
	require.NoError(t, err)
	assert.True(t, done.Msg.GetApplied())
	done, err = clients.sync.CompleteOrganizationCleanup(ctx, bearer(inboxToken, &corev1.CompleteOrganizationCleanupRequest{OrgId: clients.org}))
	require.NoError(t, err)
	assert.False(t, done.Msg.GetApplied(), "a repeat is safe")
	listed, err = clients.sync.ListPurgedOrganizations(ctx, bearer(inboxToken, &corev1.ListPurgedOrganizationsRequest{}))
	require.NoError(t, err)
	assert.Empty(t, listed.Msg.GetOrgIds())

	_, err = clients.sync.CompleteOrganizationCleanup(ctx, bearer(inboxToken, &corev1.CompleteOrganizationCleanupRequest{OrgId: "not-an-org"}))
	requireReason(t, err, reason.InvalidArgument)
}

func TestPurgedOrganizationCleanupRequiresTheInboxToken(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t)
	ctx := t.Context()
	for name, token := range map[string]string{"tenant key": "key", "worker token": workerToken, "none": ""} {
		_, err := clients.sync.ListPurgedOrganizations(ctx, bearer(token, &corev1.ListPurgedOrganizationsRequest{}))
		require.Error(t, err, name)
		_, err = clients.sync.CompleteOrganizationCleanup(ctx, bearer(token, &corev1.CompleteOrganizationCleanupRequest{OrgId: clients.org}))
		require.Error(t, err, name)
	}
}
