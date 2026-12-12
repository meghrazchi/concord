package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

// TestAgentLoopVerifySendStatusAndBudget drives the Phase 5 exit scenario
// through the invoke path of the MCP transport: an agent verifies a domain,
// sends, reads the delivery status, and is then refused with the typed
// QUOTA_EXCEEDED error once its budget is spent. Every call, refused or not,
// leaves an audit record.
func TestAgentLoopVerifySendStatusAndBudget(t *testing.T) {
	t.Parallel()
	const recipientBudget = 2
	testEnv := newEnv(t, func(core *toolstest.Core) { core.Budget = recipientBudget })
	invoke := func(tool, input string) tools.Result {
		return testEnv.inv.Invoke(t.Context(), tools.Invocation{
			Tool: tool, Input: []byte(input), Call: testEnv.call(t), Action: tools.ActionMCP,
		})
	}

	verify := invoke("domains.verify_dns", `{"domain":"example.org"}`)
	require.False(t, verify.IsError, verify.Fix)
	assert.Equal(t, "example.org", asMap(t, asMap(t, verify.Content)["domain"])["name"])

	send := invoke("send.transactional", sendArgs(`["a@example.net","b@example.net"]`, ""))
	require.False(t, send.IsError, send.Fix)
	messageID, _ := asMap(t, send.Content)["message_id"].(string)
	require.NotEmpty(t, messageID)

	status := invoke("messages.get_status", `{"message_id":"msg_1"}`)
	require.False(t, status.IsError, status.Fix)
	assert.Equal(t, "msg_1", asMap(t, asMap(t, status.Content)["message"])["id"])

	exhausted := invoke("send.transactional", sendArgs(`["c@example.net"]`, `,"idempotency_key":"k2"`))
	require.True(t, exhausted.IsError)
	assert.Equal(t, reason.QuotaExceeded, exhausted.Reason, "budget exhaustion is the typed QUOTA_EXCEEDED error")
	assert.Positive(t, exhausted.RetryAfter, "the agent is told when to retry")
	assert.NotEmpty(t, exhausted.Fix)
	assert.Len(t, testEnv.fake.Sends(), 1, "the refused send never reached the queue")

	type auditRow struct {
		tool   string
		result string
	}
	events := testEnv.fake.Audits()
	got := make([]auditRow, 0, len(events))
	for _, event := range events {
		assert.Equal(t, tools.ActionMCP, event.GetAction())
		assert.Len(t, event.GetArgsSha256(), 64)
		got = append(got, auditRow{event.GetToolName(), event.GetResultReason()})
	}
	assert.Equal(t, []auditRow{
		{"domains.verify_dns", "OK"},
		{"send.transactional", "PENDING"}, // pre-send record, written before the send
		{"send.transactional", "OK"},
		{"messages.get_status", "OK"},
		{"send.transactional", "PENDING"},
		{"send.transactional", "QUOTA_EXCEEDED"},
	}, got, "every call appears in the audit log, send calls before and after")
}
