package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newExport(t *testing.T, org model.OrgID, subject model.ExportSubject, user model.UserID, n int) model.PrivacyExport {
	t.Helper()
	return model.PrivacyExport{
		ID: model.NewPrivacyExportID(newUUID(t)), OrgID: org, Subject: subject, SubjectUserID: user,
		RequestedBy: "key_x", Status: model.ExportPending, CreatedAt: at(n), LeaseUntil: at(n),
	}
}

// RunPrivacyStoreSuite checks ports.PrivacyStore and the audit filters.
func RunPrivacyStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("one pending export per subject", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		first, err := stores.Privacy.CreatePrivacyExport(ctx, org.ID, newExport(t, org.ID, model.ExportOrganization, "", 0))
		require.NoError(t, err)
		again, err := stores.Privacy.CreatePrivacyExport(ctx, org.ID, newExport(t, org.ID, model.ExportOrganization, "", 1))
		require.NoError(t, err)
		assert.Equal(t, first.ID, again.ID)
		user := model.NewUserID(newUUID(t))
		own, err := stores.Privacy.CreatePrivacyExport(ctx, org.ID, newExport(t, org.ID, model.ExportUser, user, 2))
		require.NoError(t, err)
		assert.NotEqual(t, first.ID, own.ID)

		all, err := stores.Privacy.ListPrivacyExports(ctx, org.ID, model.ExportVisibility{Organization: true, UserID: user}, model.PageRequest{})
		require.NoError(t, err)
		require.Len(t, all.Items, 2)
		assert.Equal(t, own.ID, all.Items[0].ID, "newest first")
		mine, err := stores.Privacy.ListPrivacyExports(ctx, org.ID, model.ExportVisibility{UserID: user}, model.PageRequest{})
		require.NoError(t, err)
		require.Len(t, mine.Items, 1)

		_, err = stores.Privacy.GetPrivacyExport(ctx, other.ID, first.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "another tenant's export is not found")
	})

	t.Run("claim, finish and expire", func(t *testing.T) {
		stores := newStores(t)
		org := newOrg(t, stores)
		ctx := t.Context()
		export, err := stores.Privacy.CreatePrivacyExport(ctx, org.ID, newExport(t, org.ID, model.ExportOrganization, "", 0))
		require.NoError(t, err)

		claimed, err := stores.Privacy.ClaimPrivacyExports(ctx, at(1), at(100), 10)
		require.NoError(t, err)
		job := findExport(t, claimed, export.ID)
		assert.Equal(t, 1, job.Attempts)
		leased, err := stores.Privacy.ClaimPrivacyExports(ctx, at(2), at(100), 10)
		require.NoError(t, err)
		for i := range leased {
			assert.NotEqual(t, export.ID, leased[i].ID, "a leased job is not claimed again")
		}

		stale := job
		stale.Attempts = 0
		stale.Status = model.ExportFailed
		written, err := stores.Privacy.FinishPrivacyExport(ctx, org.ID, stale)
		require.NoError(t, err)
		assert.False(t, written, "a lost lease writes nothing")

		job.Status, job.BlobKey, job.SizeBytes = model.ExportCompleted, "exports/x.zip", 7
		job.CompletedAt, job.ExpiresAt, job.LeaseUntil = at(3), at(3).Add(time.Hour), at(3)
		written, err = stores.Privacy.FinishPrivacyExport(ctx, org.ID, job)
		require.NoError(t, err)
		require.True(t, written)
		got, err := stores.Privacy.GetPrivacyExport(ctx, org.ID, export.ID)
		require.NoError(t, err)
		assert.Equal(t, model.ExportCompleted, got.Status)
		assert.Equal(t, "exports/x.zip", got.BlobKey)

		due, err := stores.Privacy.ClaimPrivacyExports(ctx, job.ExpiresAt, job.ExpiresAt.Add(time.Minute), 10)
		require.NoError(t, err)
		assert.Equal(t, model.ExportCompleted, findExport(t, due, export.ID).Status)
	})

	t.Run("audit filters", func(t *testing.T) {
		stores := newStores(t)
		org, other := newOrg(t, stores), newOrg(t, stores)
		ctx := t.Context()
		for i, action := range []string{"privacy.export_request", "privacy.export_done", "domain.delete"} {
			event := newAudit(t, org.ID, i)
			event.Action = action
			require.NoError(t, stores.Audit.AppendAudit(ctx, org.ID, event))
		}
		require.NoError(t, stores.Audit.AppendAudit(ctx, other.ID, newAudit(t, other.ID, 1)))

		count := func(filter model.AuditFilter) int {
			page, err := stores.Audit.ListAudit(ctx, org.ID, filter, model.PageRequest{})
			require.NoError(t, err)
			return len(page.Items)
		}
		assert.Equal(t, 3, count(model.AuditFilter{}))
		assert.Equal(t, 2, count(model.AuditFilter{Action: "privacy."}))
		assert.Equal(t, 1, count(model.AuditFilter{Action: "domain.delete"}))
		assert.Equal(t, 0, count(model.AuditFilter{Action: "privacy"}), "no prefix without the dot")
		assert.Equal(t, 0, count(model.AuditFilter{ActorType: model.ActorStaff}))
		assert.Equal(t, 3, count(model.AuditFilter{ActorID: "key_x"}))
		assert.Equal(t, 1, count(model.AuditFilter{From: at(1), To: at(2)}))

		page, err := stores.Audit.ListPlatformAudit(ctx, model.AuditFilter{OrgID: other.ID}, model.PageRequest{})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.Equal(t, other.ID, page.Items[0].OrgID)
		_, err = stores.Audit.ListAudit(ctx, org.ID, model.AuditFilter{Action: "%"}, model.PageRequest{})
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}

func findExport(t *testing.T, exports []model.PrivacyExport, id model.PrivacyExportID) model.PrivacyExport {
	t.Helper()
	for i := range exports {
		if exports[i].ID == id {
			return exports[i]
		}
	}
	require.Failf(t, "export not claimed", "%s", id)
	return model.PrivacyExport{}
}
