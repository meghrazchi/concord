package memory_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunBlobStoreSuite(t, func(*testing.T) ports.BlobStore { return memory.New() })
}

func TestDeleteOrganizationRemovesOnlyThatOrganization(t *testing.T) {
	t.Parallel()
	store := memory.New()
	org := model.NewOrgID(model.UUID{1})
	other := model.NewOrgID(model.UUID{2})
	for _, key := range []string{"mime/a", "mime/b"} {
		_, err := store.Put(t.Context(), org, key, strings.NewReader("x"), 10)
		require.NoError(t, err)
	}
	_, err := store.Put(t.Context(), other, "mime/a", strings.NewReader("x"), 10)
	require.NoError(t, err)

	removed, err := store.DeleteOrganization(t.Context(), org)
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	_, err = store.Get(t.Context(), org, "mime/a")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = store.Get(t.Context(), other, "mime/a")
	require.NoError(t, err, "another organization keeps its blobs")

	removed, err = store.DeleteOrganization(t.Context(), org)
	require.NoError(t, err)
	assert.Zero(t, removed, "a rerun finds nothing")
}

func TestDeleteOrganizationRefusesBadInput(t *testing.T) {
	t.Parallel()
	store := memory.New()
	_, err := store.DeleteOrganization(t.Context(), "not-an-org")
	require.ErrorIs(t, err, model.ErrInvalid)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = store.DeleteOrganization(canceled, model.NewOrgID(model.UUID{1}))
	require.ErrorIs(t, err, context.Canceled)
}
