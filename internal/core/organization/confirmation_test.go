package organization_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestRequestDeletionNeedsTheSlugAsConfirmation(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	for _, wrong := range []string{"", "ACME", "other", " acme"} {
		_, err := fix.svc.RequestDeletion(t.Context(), fix.org, fix.owner, wrong, "")
		require.ErrorIs(t, err, model.ErrInvalid, "%q", wrong)
	}
	got, err := fix.svc.Get(t.Context(), fix.org)
	require.NoError(t, err)
	assert.False(t, got.Deleted(), "a wrong confirmation changes nothing")
	assert.Empty(t, fix.inval.seen())
	assert.Empty(t, fix.actions(t, fix.org))
}
