package porttest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newSuppression(t *testing.T, orgID model.OrgID, email string, stream model.Stream, reason model.SuppressionReason, n int) model.Suppression {
	t.Helper()
	return model.Suppression{
		ID:        model.NewSuppressionID(newUUID(t)),
		OrgID:     orgID,
		Email:     email,
		Reason:    reason,
		Stream:    stream,
		Detail:    "550 5.1.1 user unknown",
		CreatedAt: at(n),
	}
}

// RunSuppressionStoreSuite checks ports.SuppressionStore.
func RunSuppressionStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("add and find", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		suppression := newSuppression(t, org.ID, "ana@example.org", model.StreamAll, model.SuppressHardBounce, 0)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, suppression.OrgID, suppression))

		for _, stream := range []model.Stream{model.StreamAll, model.StreamTransactional, model.StreamMarketing} {
			got, err := stores.Suppressions.FindSuppression(ctx, org.ID, "ana@example.org", stream)
			require.NoError(t, err, stream)
			assert.Equal(t, suppression.ID, got.ID)
			assert.Equal(t, suppression.OrgID, got.OrgID)
			assert.Equal(t, suppression.Email, got.Email)
			assert.Equal(t, suppression.Reason, got.Reason)
			assert.Equal(t, suppression.Stream, got.Stream)
			assert.Equal(t, suppression.Detail, got.Detail)
			sameTime(t, suppression.CreatedAt, got.CreatedAt)
		}

		got, err := stores.Suppressions.FindSuppression(ctx, org.ID, "ANA@EXAMPLE.ORG", model.StreamMarketing)
		require.NoError(t, err, "addresses compare case-insensitively")
		assert.Equal(t, suppression.ID, got.ID)
	})

	t.Run("stream specific entries", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		mkt := newSuppression(t, org.ID, "bob@example.org", model.StreamMarketing, model.SuppressUnsubscribed, 0)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, mkt.OrgID, mkt))

		_, err := stores.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamTransactional)
		require.ErrorIs(t, err, model.ErrNotFound, "marketing unsubscribe does not block transactional mail")
		got, err := stores.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID)
		got, err = stores.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamAll)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID)

		all := newSuppression(t, org.ID, "bob@example.org", model.StreamAll, model.SuppressComplaint, 1)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, all.OrgID, all), "same address, different stream")
		got, err = stores.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID, "exact stream entry preferred")
		got, err = stores.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamTransactional)
		require.NoError(t, err)
		assert.Equal(t, all.ID, got.ID)
	})

	t.Run("conflicts, not found and invalid", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		e := newSuppression(t, org.ID, "ana@example.org", model.StreamTransactional, model.SuppressManual, 0)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, e.OrgID, e))

		dup := newSuppression(t, org.ID, "Ana@Example.org", model.StreamTransactional, model.SuppressComplaint, 1)
		require.ErrorIs(t, stores.Suppressions.AddSuppression(ctx, dup.OrgID, dup), model.ErrConflict)
		dupID := newSuppression(t, org.ID, "zed@example.org", model.StreamTransactional, model.SuppressManual, 1)
		dupID.ID = e.ID
		require.ErrorIs(t, stores.Suppressions.AddSuppression(ctx, dupID.OrgID, dupID), model.ErrConflict)

		_, err := stores.Suppressions.FindSuppression(ctx, org.ID, "nobody@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Suppressions.RemoveSuppression(ctx, org.ID, "ana@example.org", model.StreamMarketing), model.ErrNotFound)
		ghost := missingOrg(t)
		require.ErrorIs(t, stores.Suppressions.AddSuppression(ctx, ghost, newSuppression(t, ghost, "x@example.org", model.StreamAll, model.SuppressManual, 0)), model.ErrNotFound)

		for _, mutate := range []func(*model.Suppression){
			func(s *model.Suppression) { s.ID = "" },
			func(s *model.Suppression) { s.OrgID = "" },
			func(s *model.Suppression) { s.Email = "" },
			func(s *model.Suppression) { s.CreatedAt = time.Time{} },
			func(s *model.Suppression) { s.Stream = "sms" },
			func(s *model.Suppression) { s.Reason = "" },
			func(s *model.Suppression) { s.Reason = "bored" },
		} {
			bad := newSuppression(t, org.ID, "new@example.org", model.StreamAll, model.SuppressManual, 0)
			mutate(&bad)
			require.ErrorIs(t, stores.Suppressions.AddSuppression(ctx, org.ID, bad), model.ErrInvalid)
		}
		other := newOrg(t, stores)
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			return stores.Suppressions.AddSuppression(ctx, tenant, newSuppression(t, org.ID, "tenant@example.org", model.StreamAll, model.SuppressManual, 0))
		})
		page, err := stores.Suppressions.ListSuppressions(ctx, other.ID, model.SuppressionFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "nothing stored for the other organization")
	})

	t.Run("concurrent adds of one entry", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		entries := make([]model.Suppression, raceCount)
		for i := range entries {
			entries[i] = newSuppression(t, org.ID, "race@example.org", model.StreamMarketing, model.SuppressUnsubscribed, i)
		}
		exactlyOneWins(t, race(raceCount, func(i int) error {
			return s.Suppressions.AddSuppression(ctx, org.ID, entries[i])
		}), model.ErrConflict)
		page, err := s.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{}, model.PageRequest{Size: model.MaxPageSize})
		require.NoError(t, err)
		assert.Len(t, page.Items, 1)
	})

	t.Run("remove", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		require.NoError(t, s.Suppressions.AddSuppression(ctx, org.ID, newSuppression(t, org.ID, "ana@example.org", model.StreamAll, model.SuppressManual, 0)))
		require.NoError(t, s.Suppressions.RemoveSuppression(ctx, org.ID, "ANA@example.org", model.StreamAll))
		_, err := s.Suppressions.FindSuppression(ctx, org.ID, "ana@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.Suppressions.RemoveSuppression(ctx, org.ID, "ana@example.org", model.StreamAll), model.ErrNotFound)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, org.ID, newSuppression(t, org.ID, "ana@example.org", model.StreamAll, model.SuppressManual, 1)),
			"can be added again after removal")
	})

	t.Run("tenant isolation", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, orgA.ID, newSuppression(t, orgA.ID, "ana@example.org", model.StreamAll, model.SuppressHardBounce, 0)))

		_, err := stores.Suppressions.FindSuppression(ctx, orgB.ID, "ana@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Suppressions.RemoveSuppression(ctx, orgB.ID, "ana@example.org", model.StreamAll), model.ErrNotFound)
		page, err := stores.Suppressions.ListSuppressions(ctx, orgB.ID, model.SuppressionFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, orgB.ID, newSuppression(t, orgB.ID, "ana@example.org", model.StreamAll, model.SuppressManual, 1)),
			"the same address may be suppressed by another tenant")

		got, err := stores.Suppressions.FindSuppression(ctx, orgA.ID, "ana@example.org", model.StreamAll)
		require.NoError(t, err)
		assert.Equal(t, model.SuppressHardBounce, got.Reason, "org B could not change org A's entry")
	})

	runGlobalSuppressionCases(t, newStores)
	runSuppressionBatchCases(t, newStores)

	t.Run("list pagination and filter", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		var bounces []model.Suppression
		for i := range 6 {
			reason := model.SuppressHardBounce
			if i%3 == 0 {
				reason = model.SuppressManual
			}
			e := newSuppression(t, org.ID, strings.Repeat("u", i+1)+"@example.org", model.StreamAll, reason, i)
			require.NoError(t, stores.Suppressions.AddSuppression(ctx, e.OrgID, e))
			if reason == model.SuppressHardBounce {
				bounces = append(bounces, e)
			}
		}
		all := collect(t, 4, func(p model.PageRequest) (model.Page[model.Suppression], error) {
			return stores.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{}, p)
		})
		assert.Len(t, all, 6)
		filtered := collect(t, 1, func(p model.PageRequest) (model.Page[model.Suppression], error) {
			return stores.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{Reason: model.SuppressHardBounce}, p)
		})
		require.Len(t, filtered, len(bounces))
		for i, e := range filtered {
			assert.Equal(t, bounces[len(bounces)-1-i].ID, e.ID, "newest first")
		}
		_, err := stores.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{}, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}

// runGlobalSuppressionCases checks platform-wide entries.
func runGlobalSuppressionCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("platform-wide entries block every tenant", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		global := newSuppression(t, "", "trap@example.org", model.StreamAll, model.SuppressHardBounce, 0)
		require.NoError(t, stores.Suppressions.AddGlobalSuppression(ctx, global))

		for _, org := range []model.OrgID{orgA.ID, orgB.ID} {
			for _, stream := range []model.Stream{model.StreamAll, model.StreamTransactional, model.StreamMarketing} {
				got, err := stores.Suppressions.FindSuppression(ctx, org, "TRAP@example.org", stream)
				require.NoError(t, err)
				assert.Equal(t, global.ID, got.ID)
				assert.Empty(t, got.OrgID)
				assert.Equal(t, global.Reason, got.Reason)
				sameTime(t, global.CreatedAt, got.CreatedAt)
			}
		}

		own := newSuppression(t, orgA.ID, "trap@example.org", model.StreamMarketing, model.SuppressUnsubscribed, 1)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, orgA.ID, own), "a tenant may add its own entry")
		got, err := stores.Suppressions.FindSuppression(ctx, orgA.ID, "trap@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, own.ID, got.ID, "the tenant's own entry is preferred")
		got, err = stores.Suppressions.FindSuppression(ctx, orgA.ID, "trap@example.org", model.StreamTransactional)
		require.NoError(t, err)
		assert.Equal(t, global.ID, got.ID)

		page, err := stores.Suppressions.ListSuppressions(ctx, orgB.ID, model.SuppressionFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "platform-wide entries are not listed for tenants")
		page, err = stores.Suppressions.ListSuppressions(ctx, "", model.SuppressionFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items, "an empty tenant lists nothing")
		require.ErrorIs(t, stores.Suppressions.RemoveSuppression(ctx, orgB.ID, "trap@example.org", model.StreamAll), model.ErrNotFound)
		require.ErrorIs(t, stores.Suppressions.RemoveSuppression(ctx, "", "trap@example.org", model.StreamAll), model.ErrNotFound,
			"tenant removal never reaches platform-wide entries")

		require.NoError(t, stores.Suppressions.RemoveGlobalSuppression(ctx, "Trap@Example.org"))
		_, err = stores.Suppressions.FindSuppression(ctx, orgB.ID, "trap@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, stores.Suppressions.RemoveGlobalSuppression(ctx, "trap@example.org"), model.ErrNotFound)
		got, err = stores.Suppressions.FindSuppression(ctx, orgA.ID, "trap@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, own.ID, got.ID, "the tenant's entry survives")
	})

	t.Run("platform-wide entry errors", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		global := newSuppression(t, "", "trap@example.org", model.StreamAll, model.SuppressHardBounce, 0)
		require.NoError(t, stores.Suppressions.AddGlobalSuppression(ctx, global))
		dup := newSuppression(t, "", "TRAP@example.org", model.StreamAll, model.SuppressComplaint, 1)
		require.ErrorIs(t, stores.Suppressions.AddGlobalSuppression(ctx, dup), model.ErrConflict)
		tenant := newSuppression(t, org.ID, "x@example.org", model.StreamAll, model.SuppressManual, 0)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, org.ID, tenant))
		dupID := newSuppression(t, "", "y@example.org", model.StreamAll, model.SuppressManual, 0)
		dupID.ID = tenant.ID
		require.ErrorIs(t, stores.Suppressions.AddGlobalSuppression(ctx, dupID), model.ErrConflict, "ids are unique across scopes")

		for _, mutate := range []func(*model.Suppression){
			func(s *model.Suppression) { s.ID = "" },
			func(s *model.Suppression) { s.Email = "" },
			func(s *model.Suppression) { s.OrgID = org.ID },
			func(s *model.Suppression) { s.Stream = model.StreamMarketing },
			func(s *model.Suppression) { s.Reason = "bored" },
			func(s *model.Suppression) { s.CreatedAt = time.Time{} },
		} {
			bad := newSuppression(t, "", "new@example.org", model.StreamAll, model.SuppressHardBounce, 0)
			mutate(&bad)
			require.ErrorIs(t, stores.Suppressions.AddGlobalSuppression(ctx, bad), model.ErrInvalid)
		}
	})
}

// runSuppressionBatchCases checks FindSuppressions.
func runSuppressionBatchCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("batch lookup", func(t *testing.T) {
		stores := newStores(t)
		orgA, orgB := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		all := newSuppression(t, orgA.ID, "all@example.org", model.StreamAll, model.SuppressComplaint, 0)
		mkt := newSuppression(t, orgA.ID, "mkt@example.org", model.StreamMarketing, model.SuppressUnsubscribed, 1)
		global := newSuppression(t, "", "trap@example.org", model.StreamAll, model.SuppressHardBounce, 2)
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, orgA.ID, all))
		require.NoError(t, stores.Suppressions.AddSuppression(ctx, orgA.ID, mkt))
		require.NoError(t, stores.Suppressions.AddGlobalSuppression(ctx, global))
		emails := []string{"all@example.org", "mkt@example.org", "trap@example.org", "ok@example.org", "ALL@example.org"}

		got, err := stores.Suppressions.FindSuppressions(ctx, orgA.ID, emails, model.StreamTransactional)
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, all.ID, got["all@example.org"].ID)
		assert.Equal(t, all.ID, got["ALL@example.org"].ID, "keyed by the address as passed")
		assert.Equal(t, global.ID, got["trap@example.org"].ID)
		assert.NotContains(t, got, "mkt@example.org", "marketing entry does not block transactional mail")
		assert.NotContains(t, got, "ok@example.org")

		got, err = stores.Suppressions.FindSuppressions(ctx, orgA.ID, emails, model.StreamMarketing)
		require.NoError(t, err)
		assert.Len(t, got, 4)
		assert.Equal(t, mkt.ID, got["mkt@example.org"].ID)

		got, err = stores.Suppressions.FindSuppressions(ctx, orgB.ID, emails, model.StreamMarketing)
		require.NoError(t, err)
		require.Len(t, got, 1, "org B sees only platform-wide entries")
		assert.Equal(t, global.ID, got["trap@example.org"].ID)

		got, err = stores.Suppressions.FindSuppressions(ctx, orgA.ID, nil, model.StreamAll)
		require.NoError(t, err)
		assert.Empty(t, got)
		_, err = stores.Suppressions.FindSuppressions(ctx, orgA.ID, make([]string, ports.MaxSuppressionLookup+1), model.StreamAll)
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
