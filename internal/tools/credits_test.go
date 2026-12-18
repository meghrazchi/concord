package tools_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

func TestInvokeCreditsGet(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, func(fake *toolstest.Core) {
		fake.Credits = &corev1.GetCreditsResponse{
			Balance: 2500, Currency: "usd", NextExpiryTime: timestamppb.New(time.Date(2027, 1, 16, 10, 0, 0, 0, time.UTC)), NextExpiryAmount: 500,
		}
	})
	res := testEnv.invoke(t, "credits.get", `{}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.InDelta(t, 2500, out["balance"], 0)
	assert.Equal(t, "usd", out["currency"])
	assert.Equal(t, "2027-01-16T10:00:00Z", out["next_expiry_at"])
	assert.InDelta(t, 500, out["next_expiry_amount"], 0)

	empty := newEnv(t, nil).invoke(t, "credits.get", `{}`)
	require.False(t, empty.IsError, empty.Fix)
	emptyOut := asMap(t, empty.Content)
	assert.InDelta(t, 0, emptyOut["balance"], 0)
	assert.NotContains(t, emptyOut, "next_expiry_at", "no expiry is absent, not an empty string")
}

func TestInvokeCreditsGetRefusals(t *testing.T) {
	t.Parallel()
	res := newEnv(t, nil).invoke(t, "credits.get", `{"org_id":"org_x"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	noScope := newEnv(t, nil, "usage:read", "settings:read")
	res = noScope.invoke(t, "credits.get", `{}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Contains(t, res.Fix, "credits:read")
}

// TestNoToolWritesCredits keeps the rule of ADR-027: an organization, and so
// an agent acting for it, reads credits and never writes them.
func TestNoToolWritesCredits(t *testing.T) {
	t.Parallel()
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	for _, tool := range reg.Tools() {
		if tool.Scope == tools.ScopeCreditsRead {
			assert.Equal(t, tools.RiskRead, tool.Risk, "%s reads credits", tool.Name)
		}
		assert.NotEqual(t, "credits:write", tool.Scope, "%s writes credits", tool.Name)
		if len(tool.Name) > 8 && tool.Name[:8] == "credits." {
			assert.Equal(t, "credits.get", tool.Name, "the only credit tool reads the balance")
		}
	}
}
