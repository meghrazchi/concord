package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeRotateDKIMNeedsConfirmation(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"example.com"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Empty(t, testEnv.fake.Rotations(), "nothing rotates without confirmation")

	res = testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"example.com","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "dom_a", out["domain"].(map[string]any)["id"])
	keys := out["dkim_keys"].([]any)
	require.Len(t, keys, 2)
	active, pending := keys[0].(map[string]any), keys[1].(map[string]any)
	assert.Equal(t, "active", active["status"])
	assert.NotEmpty(t, active["activated_at"])
	assert.Equal(t, "pending", pending["status"])
	assert.Equal(t, "c20261208", pending["selector"])
	assert.NotContains(t, pending, "activated_at", "unset times are omitted")
	records := out["records"].([]any)
	require.Len(t, records, 1)
	assert.Equal(t, "dkim", records[0].(map[string]any)["purpose"])
	assert.Equal(t, false, records[0].(map[string]any)["required"])

	rot := testEnv.fake.Rotations()
	require.Len(t, rot, 1)
	assert.Equal(t, "dom_a", rot[0].GetDomainId())
	assert.NotEmpty(t, rot[0].GetIdempotencyKey())
}

func TestInvokeRotateDKIMErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"example.org","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.DomainNotVerified, res.Reason, "a pending domain is not rotated")

	res = testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"dom_a","confirm":true}`)
	require.False(t, res.IsError, res.Fix)
	res = testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"dom_a","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.AlreadyExists, res.Reason, "one rotation at a time")

	res = testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"nope.example","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.NotFound, res.Reason)

	res = testEnv.invoke(t, "domains.rotate_dkim", `{"domain":"example.com","confirm":true,"extra":1}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	readOnly := newEnv(t, nil, "dns:read", "audit:write")
	res = readOnly.invoke(t, "domains.rotate_dkim", `{"domain":"dom_a","confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Empty(t, readOnly.fake.Rotations())
}
