package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeMessagesLint(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "messages.lint", `{"from":"App <app@example.com>","subject":"Hi",`+
		`"html":"<a href=\"https://bit.ly/x\">x</a>","headers":{"X-B":"2","Reply-To":"r@example.com"}}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "warn", out["verdict"])
	assert.InDelta(t, 3, out["score"], 0)
	assert.InDelta(t, 10, out["reject_score"], 0)
	assert.Equal(t, []any{map[string]any{
		"rule": "URL_SHORTENER", "weight": 3.0, "count": 1.0,
		"summary": "A link goes through a public URL shortener.", "fix": "Link directly to the destination.",
	}}, out["findings"])
	assert.NotContains(t, out, "spam")
	assert.Empty(t, testEnv.fake.Sends(), "linting never sends")

	res = testEnv.invoke(t, "messages.lint", `{"from":"app@example.com","to":["a@example.net"],"subject":"spam","text":"hello"}`)
	require.False(t, res.IsError, res.Fix)
	out = asMap(t, res.Content)
	assert.Equal(t, "pass", out["verdict"])
	assert.Equal(t, []any{}, out["findings"])
	spam := out["spam"].(map[string]any)
	assert.Equal(t, "unavailable", spam["verdict"])
	assert.Equal(t, []any{}, spam["symbols"])
}

func TestInvokeMessagesLintErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for name, args := range map[string]string{
		"no body":       `{"from":"app@example.com","subject":"Hi"}`,
		"unknown field": `{"from":"app@example.com","subject":"Hi","text":"x","bcc":["a@example.net"]}`,
		"no subject":    `{"from":"app@example.com","text":"x"}`,
	} {
		res := e.invoke(t, "messages.lint", args)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}

	dnsOnly := newEnv(t, nil, "dns:read", "audit:write")
	res := dnsOnly.invoke(t, "messages.lint", `{"from":"app@example.com","subject":"Hi","text":"x"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason, "send:tx is required")
}
