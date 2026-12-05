package porttest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// RunOrganizationStoreSuite checks ports.OrganizationStore.
func RunOrganizationStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("create and get", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		got, err := s.Organizations.GetOrganization(t.Context(), org.ID)
		require.NoError(t, err)
		assert.Equal(t, org.ID, got.ID)
		assert.Equal(t, org.Slug, got.Slug)
		assert.Equal(t, org.Name, got.Name)
		assert.Equal(t, org.TrustTier, got.TrustTier)
		assert.Equal(t, org.DailySendQuota, got.DailySendQuota)
		sameTime(t, org.CreatedAt, got.CreatedAt)
	})

	t.Run("not found", func(t *testing.T) {
		s := newStores(t)
		_, err := s.Organizations.GetOrganization(t.Context(), missingOrg(t))
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("conflicts", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		dupID := org
		dupID.Slug = unique("other-")
		require.ErrorIs(t, s.Organizations.CreateOrganization(t.Context(), dupID), model.ErrConflict)

		dupSlug := org
		dupSlug.ID = missingOrg(t)
		require.ErrorIs(t, s.Organizations.CreateOrganization(t.Context(), dupSlug), model.ErrConflict)
	})

	t.Run("concurrent creates with one slug", func(t *testing.T) {
		s := newStores(t)
		slug := unique("race-")
		orgs := make([]model.Organization, raceCount)
		for i := range orgs {
			orgs[i] = model.Organization{ID: missingOrg(t), Slug: slug, Name: "Race", CreatedAt: base}
		}
		exactlyOneWins(t, race(raceCount, func(i int) error {
			return s.Organizations.CreateOrganization(t.Context(), orgs[i])
		}), model.ErrConflict)
	})

	t.Run("invalid", func(t *testing.T) {
		s := newStores(t)
		require.ErrorIs(t, s.Organizations.CreateOrganization(t.Context(), model.Organization{Slug: "x"}), model.ErrInvalid)
		require.ErrorIs(t, s.Organizations.CreateOrganization(t.Context(), model.Organization{ID: missingOrg(t)}), model.ErrInvalid)
		require.ErrorIs(t, s.Organizations.CreateOrganization(t.Context(), model.Organization{ID: missingOrg(t), Slug: unique("org-")}), model.ErrInvalid,
			"created_at is required")
	})
}
