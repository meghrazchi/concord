package porttest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func newAudit(t *testing.T, orgID model.OrgID, n int) model.AuditEvent {
	t.Helper()
	return model.AuditEvent{
		ID:           model.NewAuditEventID(newUUID(t)),
		OrgID:        orgID,
		ActorType:    model.ActorMCPToken,
		ActorID:      "key_x",
		Action:       "mcp.tool_call",
		ToolName:     "send.transactional",
		ArgsSHA256:   "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		ResultReason: "OK",
		Duration:     120 * time.Millisecond,
		RequestID:    unique("req_"),
		OccurredAt:   at(n),
	}
}

// RunAuditStoreSuite checks ports.AuditStore.
func RunAuditStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()

	t.Run("append and list", func(t *testing.T) {
		s := newStores(t)
		org, other := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		events := make([]model.AuditEvent, 0, 5)
		for i := range 5 {
			e := newAudit(t, org.ID, i)
			require.NoError(t, s.Audit.AppendAudit(ctx, e))
			events = append(events, e)
		}
		require.NoError(t, s.Audit.AppendAudit(ctx, newAudit(t, other.ID, 0)))

		got := collect(t, 2, func(p model.PageRequest) (model.Page[model.AuditEvent], error) {
			return s.Audit.ListAudit(ctx, org.ID, p)
		})
		require.Len(t, got, 5)
		for i := range got {
			e, want := &got[i], &events[4-i]
			assert.Equal(t, want.ID, e.ID, "newest first")
			assert.Equal(t, want.OrgID, e.OrgID)
			assert.Equal(t, want.ActorType, e.ActorType)
			assert.Equal(t, want.ActorID, e.ActorID)
			assert.Equal(t, want.Action, e.Action)
			assert.Equal(t, want.ToolName, e.ToolName)
			assert.Equal(t, want.ArgsSHA256, e.ArgsSHA256)
			assert.Equal(t, want.ResultReason, e.ResultReason)
			assert.Equal(t, want.Duration, e.Duration)
			assert.Equal(t, want.RequestID, e.RequestID)
			sameTime(t, want.OccurredAt, e.OccurredAt)
		}
		_, err := s.Audit.ListAudit(ctx, org.ID, model.PageRequest{Cursor: "%%bad%%"})
		require.ErrorIs(t, err, model.ErrInvalid)
	})

	t.Run("conflict, not found and invalid", func(t *testing.T) {
		s := newStores(t)
		org := newOrg(t, s)
		ctx := t.Context()
		e := newAudit(t, org.ID, 0)
		require.NoError(t, s.Audit.AppendAudit(ctx, e))
		require.ErrorIs(t, s.Audit.AppendAudit(ctx, e), model.ErrConflict)
		require.ErrorIs(t, s.Audit.AppendAudit(ctx, newAudit(t, missingOrg(t), 0)), model.ErrNotFound)
		bad := newAudit(t, org.ID, 0)
		bad.ID = ""
		require.ErrorIs(t, s.Audit.AppendAudit(ctx, bad), model.ErrInvalid)
		bad = newAudit(t, org.ID, 0)
		bad.OrgID = ""
		require.ErrorIs(t, s.Audit.AppendAudit(ctx, bad), model.ErrInvalid)
	})

	t.Run("tenant isolation", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		require.NoError(t, s.Audit.AppendAudit(ctx, newAudit(t, a.ID, 0)))
		page, err := s.Audit.ListAudit(ctx, b.ID, model.PageRequest{})
		require.NoError(t, err)
		assert.Empty(t, page.Items)
	})
}
