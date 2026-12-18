package model

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDisputeValidators(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	resolution := DisputeResolution{Decision: DecisionReject, Reason: "no proof", Ticket: "T-1", ResolvedBy: "staff", ResolvedAt: now}
	dispute := DomainDispute{ID: "dsp_x", Name: "a.example", Token: "tok", Contact: "me", CreatedAt: now}
	claim := DomainClaim{ID: "dom_x", Name: "a.example", Token: "tok", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	query := DomainDisputeQuery{Limit: 10}

	tests := []struct {
		name    string
		check   func() error
		wantErr bool
	}{
		{"resolution ok", resolution.Validate, false},
		{"resolution bad decision", func() error { r := resolution; r.Decision = "x"; return r.Validate() }, true},
		{"resolution no reason", func() error { r := resolution; r.Reason = " "; return r.Validate() }, true},
		{"resolution no ticket", func() error { r := resolution; r.Ticket = ""; return r.Validate() }, true},
		{"resolution no staff", func() error { r := resolution; r.ResolvedBy = ""; return r.Validate() }, true},
		{"resolution no time", func() error { r := resolution; r.ResolvedAt = time.Time{}; return r.Validate() }, true},
		{"dispute ok", dispute.Validate, false},
		{"dispute no id", func() error { d := dispute; d.ID = ""; return d.Validate() }, true},
		{"dispute long contact", func() error {
			d := dispute
			d.Contact = strings.Repeat("a", MaxDisputeContactLen+1)
			return d.Validate()
		}, true},
		{"dispute no time", func() error { d := dispute; d.CreatedAt = time.Time{}; return d.Validate() }, true},
		{"claim ok", claim.Validate, false},
		{"claim no token", func() error { c := claim; c.Token = ""; return c.Validate() }, true},
		{"claim expires before start", func() error { c := claim; c.ExpiresAt = now; return c.Validate() }, true},
		{"query ok", query.Validate, false},
		{"query bad status", func() error { q := query; q.Status = "x"; return q.Validate() }, true},
		{"query zero limit", func() error { q := query; q.Limit = 0; return q.Validate() }, true},
		{"query after without time", func() error { q := query; q.After = "dsp_x"; return q.Validate() }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.wantErr {
				require.Error(t, tc.check())
				return
			}
			require.NoError(t, tc.check())
		})
	}
}

func TestDisputeEnumsAndIDs(t *testing.T) {
	t.Parallel()
	require.Equal(t, DisputeTransferred, DecisionTransfer.Status())
	require.Equal(t, DisputeRejected, DecisionReject.Status())
	require.True(t, DisputeOpen.Valid())
	require.False(t, DisputeStatus("x").Valid())
	require.False(t, DisputeDecision("x").Valid())
	require.True(t, DomainPending.CanPause())
	require.False(t, DomainSuspended.CanPause())

	id := NewDisputeID(UUID{3})
	parsed, err := ParseDisputeID(string(id))
	require.NoError(t, err)
	require.Equal(t, id, parsed)
	_, err = id.UUID()
	require.NoError(t, err)
	_, err = ParseDisputeID("bad")
	require.Error(t, err)
}
