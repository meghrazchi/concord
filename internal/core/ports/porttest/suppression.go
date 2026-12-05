package porttest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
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
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		e := newSuppression(t, org.ID, "ana@example.org", model.StreamAll, model.SuppressHardBounce, 0)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, e.OrgID, e))

		for _, stream := range []model.Stream{model.StreamAll, model.StreamTransactional, model.StreamMarketing} {
			got, err := s.Suppressions.FindSuppression(ctx, org.ID, "ana@example.org", stream)
			require.NoError(t, err, stream)
			assert.Equal(t, e.ID, got.ID)
			assert.Equal(t, e.OrgID, got.OrgID)
			assert.Equal(t, e.Email, got.Email)
			assert.Equal(t, e.Reason, got.Reason)
			assert.Equal(t, e.Stream, got.Stream)
			assert.Equal(t, e.Detail, got.Detail)
			sameTime(t, e.CreatedAt, got.CreatedAt)
		}

		got, err := s.Suppressions.FindSuppression(ctx, org.ID, "ANA@EXAMPLE.ORG", model.StreamMarketing)
		require.NoError(t, err, "addresses compare case-insensitively")
		assert.Equal(t, e.ID, got.ID)
	})

	t.Run("stream specific entries", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		mkt := newSuppression(t, org.ID, "bob@example.org", model.StreamMarketing, model.SuppressUnsubscribed, 0)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, mkt.OrgID, mkt))

		_, err := s.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamTransactional)
		require.ErrorIs(t, err, model.ErrNotFound, "marketing unsubscribe does not block transactional mail")
		got, err := s.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID)
		got, err = s.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamAll)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID)

		all := newSuppression(t, org.ID, "bob@example.org", model.StreamAll, model.SuppressComplaint, 1)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, all.OrgID, all), "same address, different stream")
		got, err = s.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamMarketing)
		require.NoError(t, err)
		assert.Equal(t, mkt.ID, got.ID, "exact stream entry preferred")
		got, err = s.Suppressions.FindSuppression(ctx, org.ID, "bob@example.org", model.StreamTransactional)
		require.NoError(t, err)
		assert.Equal(t, all.ID, got.ID)
	})

	t.Run("conflicts, not found and invalid", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		e := newSuppression(t, org.ID, "ana@example.org", model.StreamTransactional, model.SuppressManual, 0)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, e.OrgID, e))

		dup := newSuppression(t, org.ID, "Ana@Example.org", model.StreamTransactional, model.SuppressComplaint, 1)
		require.ErrorIs(t, s.Suppressions.AddSuppression(ctx, dup.OrgID, dup), model.ErrConflict)
		dupID := newSuppression(t, org.ID, "zed@example.org", model.StreamTransactional, model.SuppressManual, 1)
		dupID.ID = e.ID
		require.ErrorIs(t, s.Suppressions.AddSuppression(ctx, dupID.OrgID, dupID), model.ErrConflict)

		_, err := s.Suppressions.FindSuppression(ctx, org.ID, "nobody@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.Suppressions.RemoveSuppression(ctx, org.ID, "ana@example.org", model.StreamMarketing), model.ErrNotFound)
		ghost := missingOrg(t)
		require.ErrorIs(t, s.Suppressions.AddSuppression(ctx, ghost, newSuppression(t, ghost, "x@example.org", model.StreamAll, model.SuppressManual, 0)), model.ErrNotFound)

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
			require.ErrorIs(t, s.Suppressions.AddSuppression(ctx, org.ID, bad), model.ErrInvalid)
		}
		other := newOrg(t, s)
		checkTenantArgument(t, org.ID, other.ID, func(tenant model.OrgID) error {
			return s.Suppressions.AddSuppression(ctx, tenant, newSuppression(t, org.ID, "tenant@example.org", model.StreamAll, model.SuppressManual, 0))
		})
		page, err := s.Suppressions.ListSuppressions(ctx, other.ID, model.SuppressionFilter{}, model.PageRequest{})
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
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		require.NoError(t, s.Suppressions.AddSuppression(ctx, a.ID, newSuppression(t, a.ID, "ana@example.org", model.StreamAll, model.SuppressHardBounce, 0)))

		_, err := s.Suppressions.FindSuppression(ctx, b.ID, "ana@example.org", model.StreamAll)
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, s.Suppressions.RemoveSuppression(ctx, b.ID, "ana@example.org", model.StreamAll), model.ErrNotFound)
		page, err := s.Suppressions.ListSuppressions(ctx, b.ID, model.SuppressionFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)
		require.NoError(t, s.Suppressions.AddSuppression(ctx, b.ID, newSuppression(t, b.ID, "ana@example.org", model.StreamAll, model.SuppressManual, 1)),
			"the same address may be suppressed by another tenant")

		got, err := s.Suppressions.FindSuppression(ctx, a.ID, "ana@example.org", model.StreamAll)
		require.NoError(t, err)
		assert.Equal(t, model.SuppressHardBounce, got.Reason, "org B could not change org A's entry")
	})

	t.Run("list pagination and filter", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		var bounces []model.Suppression
		for i := range 6 {
			reason := model.SuppressHardBounce
			if i%3 == 0 {
				reason = model.SuppressManual
			}
			e := newSuppression(t, org.ID, strings.Repeat("u", i+1)+"@example.org", model.StreamAll, reason, i)
			require.NoError(t, s.Suppressions.AddSuppression(ctx, e.OrgID, e))
			if reason == model.SuppressHardBounce {
				bounces = append(bounces, e)
			}
		}
		all := collect(t, 4, func(p model.PageRequest) (model.Page[model.Suppression], error) {
			return s.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{}, p)
		})
		assert.Len(t, all, 6)
		filtered := collect(t, 1, func(p model.PageRequest) (model.Page[model.Suppression], error) {
			return s.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{Reason: model.SuppressHardBounce}, p)
		})
		require.Len(t, filtered, len(bounces))
		for i, e := range filtered {
			assert.Equal(t, bounces[len(bounces)-1-i].ID, e.ID, "newest first")
		}
		_, err := s.Suppressions.ListSuppressions(ctx, org.ID, model.SuppressionFilter{}, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}
