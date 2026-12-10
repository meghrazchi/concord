//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agentLoopBudget is the recipients per hour of one MCP key on the e2e stack
// (CONCORD_MCP_HOURLY_BUDGET in deploy/compose/compose.yaml and
// scripts/e2e-local.sh). The test spends it in two sends of agentLoopRecipients.
const (
	agentLoopBudget     = 5
	agentLoopRecipients = 3
)

// agentLoopRPCID numbers the JSON-RPC requests of the agent loop.
var agentLoopRPCID atomic.Int64

// databaseURL returns CONCORD_E2E_DATABASE_URL, a role that can read
// audit_logs (the compose "postgres" superuser, which bypasses row-level
// security). Outside CI the audit assertions are skipped without it; in CI a
// missing value fails, like a missing key.
func databaseURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("CONCORD_E2E_DATABASE_URL")
	if url == "" && os.Getenv("CI") != "" {
		t.Fatal("CONCORD_E2E_DATABASE_URL is not set: run make e2e against the compose stack")
	}
	return url
}

// agentTool is one MCP tools/call result.
type agentTool struct {
	isError    bool
	structured map[string]any
	errorBody  struct {
		Reason     string `json:"reason"`
		Fix        string `json:"fix"`
		RetryAfter int    `json:"retry_after"`
	}
}

// callTool runs one tools/call as the agent and decodes the result.
func callTool(t *testing.T, agent env, session, name string, arguments map[string]any) agentTool {
	t.Helper()
	_, res := mcpPost(t, agent, session, map[string]any{
		"jsonrpc": "2.0", "id": agentLoopRPCID.Add(1), "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": arguments},
	})
	result, ok := res["result"].(map[string]any)
	require.True(t, ok, "%s: %v", name, res)
	var out agentTool
	out.isError, _ = result["isError"].(bool)
	if out.isError {
		content, _ := result["content"].([]any)
		require.Len(t, content, 1, "%s: %v", name, result)
		text, _ := content[0].(map[string]any)["text"].(string)
		require.NoError(t, json.Unmarshal([]byte(text), &out.errorBody), text)
		return out
	}
	out.structured, ok = result["structuredContent"].(map[string]any)
	require.True(t, ok, "%s has no structured content: %v", name, result)
	return out
}

// openAgentSession initializes an MCP session with the agent's key.
func openAgentSession(t *testing.T, agent env) string {
	t.Helper()
	session, _ := mcpPost(t, agent, "", map[string]any{
		"jsonrpc": "2.0", "id": agentLoopRPCID.Add(1), "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "e2e-agent", "version": "0"},
		},
	})
	require.NotEmpty(t, session)
	mcpPost(t, agent, session, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return session
}

// createAgentKey creates a concord_mcp_ key with the scopes the loop needs and
// returns its credential ID (the actor in audit_logs) and secret.
func createAgentKey(t *testing.T, stack env) (credentialID, secret string) {
	t.Helper()
	code, body, _ := call(t, http.MethodPost, stack.api+"/v1/credentials", stack.key,
		map[string]string{"Idempotency-Key": "e2e-agent-key-" + stack.run},
		map[string]any{
			"name": "e2e agent " + stack.run, "kind": "mcp",
			"scopes": []string{"send:tx", "send:read", "dns:read", "dns:write"},
		})
	require.Equal(t, http.StatusCreated, code, string(body))
	var created struct {
		Credential struct {
			ID string `json:"id"`
		} `json:"credential"`
		Secret string `json:"secret"`
	}
	require.NoError(t, json.Unmarshal(body, &created))
	require.True(t, strings.HasPrefix(created.Secret, "concord_mcp_"), "an MCP key, got a different kind")
	return created.Credential.ID, created.Secret
}

// createPendingDomain adds a domain whose DNS the agent will check. It is a
// new name, not the seed domain: verifying the seed domain would degrade it
// (example.test never resolves) and block every other send of the suite.
func createPendingDomain(t *testing.T, stack env) string {
	t.Helper()
	name := "agent-" + stack.run + ".example.test"
	code, body, _ := call(t, http.MethodPost, stack.api+"/v1/domains", stack.key,
		map[string]string{"Idempotency-Key": "e2e-agent-domain-" + stack.run},
		map[string]any{"name": name})
	require.Equal(t, http.StatusCreated, code, string(body))
	return name
}

type auditRow struct {
	Action, Tool, Result string
}

// readAuditRows returns the tool-call audit rows of one actor, oldest first.
func readAuditRows(ctx context.Context, t *testing.T, url, actorID string) []auditRow {
	t.Helper()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx, `
		SELECT action, tool_name, result_reason FROM audit_logs
		WHERE actor_id = $1 AND tool_name <> ''
		ORDER BY occurred_at, id`, actorID)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (auditRow, error) {
		var r auditRow
		return r, row.Scan(&r.Action, &r.Tool, &r.Result)
	})
	require.NoError(t, err)
	return got
}

func recipientList(prefix string) []string {
	to := make([]string, agentLoopRecipients)
	for i := range to {
		to[i] = fmt.Sprintf("%s-%d@example.org", prefix, i)
	}
	return to
}

// TestAgentLoopOverMCP is the Phase 5 exit scenario against the real stack: an
// agent with a concord_mcp_ key verifies a domain's DNS, sends, reads the
// message status, spends its send budget until the typed error, and every
// call leaves its audit_logs row.
//
//nolint:paralleltest // one ordered scenario against the shared stack
func TestAgentLoopOverMCP(t *testing.T) {
	stack := load(t)
	dbURL := databaseURL(t)
	credentialID, secret := createAgentKey(t, stack)
	domain := createPendingDomain(t, stack)
	agent := stack
	agent.key = secret
	session := openAgentSession(t, agent)

	verify := callTool(t, agent, session, "domains.verify_dns", map[string]any{"domain": domain})
	require.False(t, verify.isError, "%+v", verify.errorBody)
	checked, _ := verify.structured["checks"].([]any)
	assert.NotEmpty(t, checked, "every record of the plan is checked")
	assert.Equal(t, domain, verify.structured["domain"].(map[string]any)["name"])

	sendArgs := func(suffix string) map[string]any {
		return map[string]any{
			"from": "agent@" + stack.domain, "to": recipientList("agent-" + suffix),
			"subject": "e2e agent " + stack.run, "text": "agent loop", "idempotency_key": "e2e-agent-" + suffix + "-" + stack.run,
		}
	}
	sent := callTool(t, agent, session, "send.transactional", sendArgs("one"))
	require.False(t, sent.isError, "%+v", sent.errorBody)
	messageID, _ := sent.structured["message_id"].(string)
	require.NotEmpty(t, messageID)

	status := callTool(t, agent, session, "messages.get_status", map[string]any{"message_id": messageID})
	require.False(t, status.isError, "%+v", status.errorBody)
	message, _ := status.structured["message"].(map[string]any)
	assert.Equal(t, messageID, message["id"])
	assert.Len(t, message["recipients"], agentLoopRecipients)

	exhausted := callTool(t, agent, session, "send.transactional", sendArgs("two"))
	require.True(t, exhausted.isError, "the second send exceeds the %d-recipient budget", agentLoopBudget)
	assert.Equal(t, "QUOTA_EXCEEDED", exhausted.errorBody.Reason, "budget exhaustion is a typed error")
	assert.Positive(t, exhausted.errorBody.RetryAfter, "the agent is told when to retry")
	assert.NotEmpty(t, exhausted.errorBody.Fix)

	if dbURL == "" {
		t.Log("CONCORD_E2E_DATABASE_URL is not set: the audit_logs assertions were not run")
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const toolCall = "mcp.tool_call"
	assert.Equal(t, []auditRow{
		{toolCall, "domains.verify_dns", "OK"},
		{toolCall, "send.transactional", "PENDING"}, // written before the send
		{toolCall, "send.transactional", "OK"},
		{toolCall, "messages.get_status", "OK"},
		{toolCall, "send.transactional", "PENDING"},
		{toolCall, "send.transactional", "QUOTA_EXCEEDED"},
	}, readAuditRows(ctx, t, dbURL, credentialID), "every call appears in audit_logs")
}
