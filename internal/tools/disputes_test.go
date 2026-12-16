package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeDisputeOpenNeedsConfirmation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.dispute_open", `{"name":"taken.example","contact":"ada@acme.example"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Empty(t, testEnv.fake.Disputes(), "nothing is opened without confirmation")

	res = testEnv.invoke(t, "domains.dispute_open", `{"name":"taken.example","contact":"ada@acme.example","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	dispute := out["dispute"].(map[string]any)
	assert.Equal(t, "dsp_1", dispute["id"])
	assert.Equal(t, "taken.example", dispute["name"])
	assert.Equal(t, "open", dispute["status"])
	record := out["record"].(map[string]any)
	assert.Equal(t, "ownership", record["purpose"])
	assert.Equal(t, "TXT", record["type"])
	assert.Equal(t, "_concord.taken.example", record["name"])

	opened := testEnv.fake.Disputes()
	require.Len(t, opened, 1)
	assert.Equal(t, "taken.example", opened[0].GetName())
	assert.Equal(t, "ada@acme.example", opened[0].GetContact())
}

func TestInvokeDisputeOpenErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.dispute_open", `{"name":"example.com","contact":"ada@acme.example","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason, "a name that is already the caller's domain")

	for name, args := range map[string]string{
		"no contact":    `{"name":"taken.example","confirm":true}`,
		"no name":       `{"contact":"x","confirm":true}`,
		"unknown field": `{"name":"taken.example","contact":"x","confirm":true,"extra":1}`,
	} {
		res = testEnv.invoke(t, "domains.dispute_open", args)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}

	readOnly := newEnv(t, nil, "dns:read", "audit:write")
	res = readOnly.invoke(t, "domains.dispute_open", `{"name":"taken.example","contact":"x","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Empty(t, readOnly.fake.Disputes())
}
