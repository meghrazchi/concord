package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
)

func TestDefaultCatalogIsValid(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Default()
	require.NoError(t, err)
	assert.Equal(t, []string{"free", "growth", "restricted", "scale", "starter"}, catalog.Names())
	free, err := catalog.Lookup(catalog.DefaultName())
	require.NoError(t, err)
	assert.Equal(t, 1000, free.DailySends, "the default plan keeps the historic default daily quota")
	restricted, err := catalog.Lookup(catalog.RestrictedName())
	require.NoError(t, err)
	assert.Less(t, restricted.DailySends, free.DailySends, "non-payment must restrict, not grow, sending")
}

func TestLimitsGrowWithEveryPaidPlan(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Default()
	require.NoError(t, err)
	var previous plan.Plan
	for _, name := range []string{"free", "starter", "growth", "scale"} {
		current, err := catalog.Lookup(name)
		require.NoError(t, err)
		assert.Greater(t, current.DailySends, previous.DailySends, name)
		assert.GreaterOrEqual(t, current.Mailboxes, previous.Mailboxes, name)
		previous = current
	}
}

func TestLookupUnknownPlan(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Default()
	require.NoError(t, err)
	_, err = catalog.Lookup("platinum")
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestFor(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Default()
	require.NoError(t, err)
	tests := []struct {
		name      string
		org       model.Organization
		wantDaily int
		wantName  string
		wantKnown bool
	}{
		{"planned organization uses its plan", model.Organization{Plan: "starter", DailySendQuota: 5}, 10000, "starter", true},
		{"legacy organization keeps its own quota", model.Organization{DailySendQuota: 77}, 77, "", true},
		{"legacy organization with no quota sends nothing", model.Organization{}, 0, "", true},
		{"retired plan falls back to the quota and is flagged", model.Organization{Plan: "gone", DailySendQuota: 9}, 9, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, known := catalog.For(tt.org)
			assert.Equal(t, tt.wantDaily, got.DailySends)
			assert.Equal(t, tt.wantName, got.Name)
			assert.Equal(t, tt.wantKnown, known)
		})
	}
}

func TestParseRefusesBadFiles(t *testing.T) {
	t.Parallel()
	const okPlan = "  free: {daily_sends: 1, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 1, max_body_retention_days: 1}\n"
	header := "version: 1\ndefault_plan: free\nrestricted_plan: free\nplans:\n"
	tests := []struct {
		name string
		file string
	}{
		{"not yaml", "::: not yaml"},
		{"wrong version", "version: 2\n"},
		{"unknown key", header + okPlan + "unknown: 1\n"},
		{"default plan missing", "version: 1\ndefault_plan: nope\nrestricted_plan: free\nplans:\n" + okPlan},
		{"zero daily sends", header + "  free: {daily_sends: 0, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 1}\n"},
		{"zero mailboxes", header + "  free: {daily_sends: 1, mailboxes: 0, storage_bytes: 1, mcp_hourly_budget: 1}\n"},
		{"zero storage", header + "  free: {daily_sends: 1, mailboxes: 1, storage_bytes: 0, mcp_hourly_budget: 1}\n"},
		{"zero budget", header + "  free: {daily_sends: 1, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 0}\n"},
		{"retention above the hard ceiling", header + "  free: {daily_sends: 1, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 1, max_body_retention_days: 91}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := plan.Parse([]byte(tt.file))
			require.Error(t, err)
		})
	}
	_, err := plan.Parse([]byte(header + okPlan))
	require.NoError(t, err)
}
