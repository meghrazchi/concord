package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeUsageGet(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "usage.get", `{}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "2026-11-07", out["from"])
	assert.Equal(t, "2026-12-06", out["to"])
	assert.Equal(t, "all", out["stream"])
	days, ok := out["days"].([]any)
	require.True(t, ok)
	require.Len(t, days, 2)
	first, ok := days[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "2026-11-30", first["date"])
	assert.Equal(t, "transactional", first["stream"])
	totals, ok := out["totals"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 6, totals["accepted"], 0)
	assert.InDelta(t, 0, totals["complained"], 0, "zero counters are present")

	res = testEnv.invoke(t, "usage.get", `{"from":"2026-12-01","to":"2026-12-01","stream":"marketing"}`)
	require.False(t, res.IsError, res.Fix)
	out = asMap(t, res.Content)
	assert.Equal(t, "marketing", out["stream"])
	days, ok = out["days"].([]any)
	require.True(t, ok)
	assert.Len(t, days, 1)
}

func TestInvokeUsageGetRefusals(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for name, input := range map[string]string{
		"date shape":    `{"from":"12/01/2026"}`,
		"unknown field": `{"org_id":"org_x"}`,
		"stream":        `{"stream":"inbound"}`,
		"reversed":      `{"from":"2026-12-02","to":"2026-12-01"}`,
	} {
		res := e.invoke(t, "usage.get", input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}

	noScope := newEnv(t, nil, "dns:read", "audit:write")
	res := noScope.invoke(t, "usage.get", `{}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Contains(t, res.Fix, "usage:read")
}

func TestInvokePlanGet(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	res := testEnv.invoke(t, "plan.get", `{}`)

	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Contains(t, out, "plan")
	assert.Contains(t, out, "limits")
	assert.Contains(t, out, "accepted_today")
}
