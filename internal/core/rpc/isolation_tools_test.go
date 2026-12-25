package rpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolsrest"
)

// The cross-tenant isolation suite, agent surface. Every tool of the single
// tool registry is called as organization A naming organization B's
// resources (and the other way round) through both transports, MCP
// Streamable HTTP and the /v1/tools REST endpoints. Its surface is read from
// the registry, so a new tool fails TestEveryToolHasAnIsolationCaseOrExemption
// until it has a case in toolCases or a reasoned entry in toolExemptions.
//
// The suite runs against the real Mail Core stack of the RPC suite and not
// against internal/tools/toolstest's fake core: that fake serves one fixed
// organization ("org_test") and ignores the tenant of the key, so it cannot
// tell a tool that scopes by tenant from one that does not. The suite lives
// in this package because depguard keeps internal/core out of every other
// test; the tools packages it imports are adapters and may be imported here.

// attackKeyPlaceholder stands in a tool's arguments for an idempotency key;
// the runner replaces it with a key no other attack shares. Concurrent
// attacks that share a key collide on the core's in-progress record and
// answer UNAVAILABLE, a failure that has nothing to do with isolation.
const attackKeyPlaceholder = "{attack_key}"

// toolAttackInput is one set of arguments an attack passes to a tool.
type toolAttackInput struct {
	arguments string // JSON object
	// mustShow, when set, is text the caller's own result must contain: it
	// proves a scoped call really answered with the caller's own data, so
	// "no leak" is not just an empty answer.
	mustShow string
}

// toolCase says how one tool is proved tenant-isolated.
type toolCase struct {
	outcome isolationOutcome // outcomeDenied or outcomeScoped
	// reasons are the reason codes an outcomeDenied tool may answer with;
	// empty means NOT_FOUND or UNAUTHORIZED_SCOPE.
	reasons []reason.Reason
	// inputs build the attacks of caller naming the victim's resources.
	inputs func(caller, victim isolationOrg) []toolAttackInput
}

// toolExemptions exempts a tool from the attack with a reason. It is empty:
// every tool forwards the caller's bearer key to a Mail Core RPC, so every
// tool can be attacked. An entry needs a reason and the name of a registered
// tool.
var toolExemptions = map[string]string{}

func toolArguments(fields map[string]any) string {
	encoded, err := json.Marshal(fields)
	if err != nil {
		panic(err) // test fixtures are always encodable
	}
	return string(encoded)
}

// domainTool attacks a tool that takes a domain by ID or by name: with the
// victim's domain ID and with the victim's domain name, which the tool looks
// up among the caller's own domains.
func domainTool(extra map[string]any) toolCase {
	return toolCase{outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
		withDomain := func(domain string) toolAttackInput {
			fields := map[string]any{"domain": domain}
			for name, value := range extra {
				fields[name] = value
			}
			return toolAttackInput{arguments: toolArguments(fields)}
		}
		return []toolAttackInput{withDomain(victim.domainID), withDomain(victim.domainName)}
	}}
}

func scopedTool(arguments map[string]any) toolCase {
	return toolCase{outcome: outcomeScoped, inputs: func(_, _ isolationOrg) []toolAttackInput {
		return []toolAttackInput{{arguments: toolArguments(arguments)}}
	}}
}

// toolCases maps every tool name to its case.
func toolCases() map[string]toolCase {
	confirmed := map[string]any{"confirm": true}
	return map[string]toolCase{
		"deliverability.dmarc_summary": domainTool(nil),
		"deliverability.tls_summary":   domainTool(nil),
		"deliverability.health":        scopedTool(map[string]any{}),
		"templates.validate":           scopedTool(map[string]any{"subject": "Hi", "html": "<p>Hi</p>"}),
		"domains.apply_dns":            domainTool(map[string]any{"dry_run": false, "confirm": true}),
		"domains.get_dns_plan":         domainTool(nil),
		"domains.rotate_dkim":          domainTool(confirmed),
		"domains.dispute_open": {outcome: outcomeScoped, inputs: func(caller, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"name": victim.domainName, "contact": "dns admin of " + caller.label, "confirm": true,
			})}}
		}},
		"domains.get":               domainTool(nil),
		"domains.update_settings":   domainTool(map[string]any{"tracking_enabled": true, "confirm": true}),
		"domains.verify_dns":        domainTool(nil),
		"inbox.list_aliases":        domainTool(nil),
		"inbox.list_inbound_routes": domainTool(nil),
		"inbox.list_mailboxes":      domainTool(nil),
		"inbox.create_mailbox": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"domain": victim.domainID, "local_part": "mallory"})}}
		}},
		"inbox.create_alias": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"domain": victim.domainID, "local_part": "evil", "targets": []string{"ana@" + victim.domainName},
			})}}
		}},
		"messages.get_status": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"message_id": victim.messageID})}}
		}},
		"messages.lint": {outcome: outcomeScoped, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"from": "ceo@" + victim.domainName, "to": []string{"ana@example.org"}, "subject": "x", "text": "x",
			})}}
		}},
		"send.transactional": {
			outcome: outcomeDenied,
			reasons: []reason.Reason{reason.NotFound, reason.UnauthorizedScope, reason.DomainNotVerified, reason.DomainNotAligned},
			inputs: func(_, victim isolationOrg) []toolAttackInput {
				return []toolAttackInput{{arguments: toolArguments(map[string]any{
					"from": "ceo@" + victim.domainName, "to": []string{"ana@example.org"}, "subject": "x", "text": "x",
					"idempotency_key": attackKeyPlaceholder,
				})}}
			},
		},
		"schedules.create": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"domain": victim.domainID, "kind": "cron", "cron_expr": "0 9 * * *", "from": "ceo@" + victim.domainName,
				"recipients": []string{"ana@example.org"}, "subject": "x", "text": "x", "idempotency_key": attackKeyPlaceholder, "confirm": true,
			})}}
		}},
		"schedules.list": scopedTool(map[string]any{}),
		"schedules.cancel": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"schedule_id": victim.scheduleID})}}
		}},
		"suppressions.check": {outcome: outcomeScoped, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"email": victim.email}), mustShow: `"suppressed":false`}}
		}},
		"usage.get": scopedTool(map[string]any{}),
		"audit.list": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"action": "isolation."}), mustShow: caller.auditAction}}
		}},
		// credits.get takes no organization: the balance of the caller's own ledger; the
		// victim's balance and entry IDs must not show in the answer.
		"credits.get": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{}), mustShow: caller.creditAmount}}
		}},
		"contacts.upsert": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			email := "new-" + strings.ToLower(caller.label) + "@leads.example"
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"email": email, "provenance": "known", "idempotency_key": attackKeyPlaceholder,
				"consent": map[string]any{"source": "signup_form", "time": "2026-11-01T10:00:00Z"},
			}), mustShow: email}}
		}},
		"contacts.get": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"contact_id": victim.contactID})}}
		}},
		"contacts.list": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{}), mustShow: caller.contactEmail}}
		}},
		"audiences.list": scopedTool(map[string]any{}),
		"campaigns.create_draft": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"name": "x", "domain": victim.domainID, "audience_id": victim.audienceID, "template_slug": victim.promoSlug,
				"from": "news@" + victim.domainName, "idempotency_key": attackKeyPlaceholder,
			})}}
		}},
		"campaigns.get": {outcome: outcomeDenied, inputs: func(_, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"campaign_id": victim.campaignID})}}
		}},
		"campaigns.list": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{}), mustShow: caller.campaignID}}
		}},
		"settings.list": {outcome: outcomeScoped, inputs: func(_, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{})}}
		}},
		"settings.get": {outcome: outcomeScoped, inputs: func(_, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{"key": "sending.daily_quota"})}}
		}},
		"settings.update": {outcome: outcomeScoped, inputs: func(caller, _ isolationOrg) []toolAttackInput {
			return []toolAttackInput{{arguments: toolArguments(map[string]any{
				"key": "sending.daily_quota", "value": strconv.Itoa(int(caller.quota())), "confirm": true,
			})}}
		}},
		"emails.search": {outcome: outcomeScoped, inputs: func(caller, victim isolationOrg) []toolAttackInput {
			return []toolAttackInput{
				// Both organizations hold a message the words match: only the caller's own is found.
				{arguments: toolArguments(map[string]any{"query": "merger memo"}), mustShow: caller.mailSubject},
				{arguments: toolArguments(map[string]any{"query": victim.mailSubject})},
				{arguments: toolArguments(map[string]any{"query": "from:" + victim.mailSender})},
				{arguments: toolArguments(map[string]any{"query": ""}), mustShow: caller.mailSubject},
			}
		}},
	}
}

// toolOutcome is what a caller received from one tool call, whatever the
// transport.
type toolOutcome struct {
	isError bool
	reason  reason.Reason
	// received is every byte the caller got: the structured output, the
	// text content and the error payload, so wrapped untrusted content is
	// scanned too.
	received string
}

// toolTransport calls a tool as one organization's credential.
type toolTransport struct {
	name string
	call func(ctx context.Context, caller isolationOrg, tool, arguments string) toolOutcome
}

// toolStack serves the tool registry over both transports on top of the
// real Mail Core of an isolationStack.
type toolStack struct {
	registry   *tools.Registry
	transports []toolTransport
	// mcpToolNames are the tools tools/list shows each organization.
	mcpToolNames map[string][]string
}

func newToolStack(t *testing.T, stack *isolationStack) *toolStack {
	t.Helper()
	core := tools.NewCore(stack.coreClient, stack.coreURL)
	registry, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	invoker := tools.NewInvoker(registry, core.Audit, tools.InvokerOptions{})
	authenticator := tools.NewAuthenticator(core.Credentials, nil)

	restAPI := httptest.NewServer(toolsrest.NewHandler(invoker, authenticator, toolsrest.Config{}, nil))
	t.Cleanup(restAPI.Close)
	mcpServer, err := mcpserver.New(mcpserver.Config{PublicURL: "https://mcp.concord.example"}, invoker, authenticator, nil)
	require.NoError(t, err)
	mcpMux := http.NewServeMux()
	mcpServer.Mount(mcpMux)
	mcpHTTP := httptest.NewServer(mcpMux)
	t.Cleanup(mcpHTTP.Close)

	sessions := map[string]*mcp.ClientSession{}
	toolNames := map[string][]string{}
	for orgIndex := range stack.orgs {
		org := &stack.orgs[orgIndex]
		client := mcp.NewClient(&mcp.Implementation{Name: "isolation", Version: "1"}, nil)
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
			Endpoint:   mcpHTTP.URL + mcpserver.MCPPath,
			HTTPClient: &http.Client{Transport: bearerTransport{key: org.key, base: mcpHTTP.Client().Transport}},
		}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = session.Close() })
		sessions[org.label] = session
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, listedTool := range listed.Tools {
			toolNames[org.label] = append(toolNames[org.label], listedTool.Name)
		}
	}

	return &toolStack{
		registry: registry,
		transports: []toolTransport{
			{name: "REST", call: func(ctx context.Context, caller isolationOrg, tool, arguments string) toolOutcome {
				return callToolREST(ctx, t, restAPI.Client(), restAPI.URL, caller, tool, arguments)
			}},
			{name: "MCP", call: func(ctx context.Context, caller isolationOrg, tool, arguments string) toolOutcome {
				return callToolMCP(ctx, t, sessions[caller.label], tool, arguments)
			}},
		},
		mcpToolNames: toolNames,
	}
}

// bearerTransport sends a key as the bearer token of every request.
type bearerTransport struct {
	key  string
	base http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	authn.SetBearerToken(r.Header, b.key)
	return b.base.RoundTrip(r)
}

// callToolREST calls POST /v1/tools/{name}:invoke.
func callToolREST(ctx context.Context, t *testing.T, client *http.Client, baseURL string, caller isolationOrg, tool, arguments string) toolOutcome {
	t.Helper()
	body := `{"input":` + arguments + `}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/tools/"+tool+":invoke", strings.NewReader(body))
	require.NoError(t, err)
	authn.SetBearerToken(req.Header, caller.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	var raw bytes.Buffer
	_, err = raw.ReadFrom(res.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.StatusCode, "a tool failure is a result, not an HTTP error: %s", raw.String())

	var result tools.Result
	require.NoError(t, json.Unmarshal(raw.Bytes(), &result))
	return toolOutcome{isError: result.IsError, reason: result.Reason, received: raw.String()}
}

// callToolMCP calls tools/call on an open MCP session.
func callToolMCP(ctx context.Context, t *testing.T, session *mcp.ClientSession, tool, arguments string) toolOutcome {
	t.Helper()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(arguments)})
	require.NoError(t, err)
	var received strings.Builder
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			received.WriteString(text.Text)
		}
	}
	if structured, marshalErr := json.Marshal(result.StructuredContent); marshalErr == nil {
		received.Write(structured)
	}
	outcome := toolOutcome{isError: result.IsError, received: received.String()}
	if result.IsError {
		require.NotEmpty(t, result.Content, "an error result carries its payload")
		text, isText := result.Content[0].(*mcp.TextContent)
		require.True(t, isText)
		var payload struct {
			Reason reason.Reason `json:"reason"`
		}
		require.NoError(t, json.Unmarshal([]byte(text.Text), &payload))
		outcome.reason = payload.Reason
	}
	return outcome
}

func allowedToolReasons(c toolCase) []reason.Reason {
	if len(c.reasons) == 0 {
		return []reason.Reason{reason.NotFound, reason.UnauthorizedScope}
	}
	return c.reasons
}

func assertToolIsolated(t *testing.T, c toolCase, attack toolAttackInput, got toolOutcome, caller, victim isolationOrg) {
	t.Helper()
	switch c.outcome {
	case outcomeDenied:
		require.True(t, got.isError, "a caller must not reach another tenant's resource: %s", got.received)
		assert.Contains(t, allowedToolReasons(c), got.reason, "%s", got.received)
	case outcomeScoped:
		require.False(t, got.isError, "%s", got.received)
		if attack.mustShow != "" {
			assert.Contains(t, got.received, attack.mustShow, "a scoped answer holds the caller's own data")
		}
	case outcomeRefusedKey:
		require.Fail(t, "tools do not use outcomeRefusedKey")
	}
	for _, marker := range victim.markers {
		if strings.Contains(attack.arguments, marker) {
			continue // the caller supplied it; echoing it back reveals nothing new
		}
		assert.NotContains(t, got.received, marker, "the result leaks organization %s's data to %s", victim.label, caller.label)
	}
}

func TestEveryToolHasAnIsolationCaseOrExemption(t *testing.T) {
	t.Parallel()
	registry, err := tools.NewDefaultRegistry(tools.NewCore(nil, "http://core.invalid"))
	require.NoError(t, err)
	cases := toolCases()
	registered := map[string]bool{}
	var unexplained []string
	for _, tool := range registry.Tools() {
		registered[tool.Name] = true
		_, hasCase := cases[tool.Name]
		_, exempt := toolExemptions[tool.Name]
		if hasCase == exempt {
			unexplained = append(unexplained, tool.Name)
		}
	}
	assert.Empty(t, unexplained,
		"each tool needs exactly one of a case in toolCases or a reasoned entry in toolExemptions")
	for name, c := range cases {
		assert.True(t, registered[name], "%s is in toolCases but is not a registered tool (stale case)", name)
		assert.NotNil(t, c.inputs, "%s: a case needs attacks", name)
		assert.Contains(t, []isolationOutcome{outcomeDenied, outcomeScoped}, c.outcome, "%s: a tool is denied or scoped", name)
	}
	for name, why := range toolExemptions {
		assert.True(t, registered[name], "%s is exempt but is not a registered tool (stale exemption)", name)
		assert.NotEmpty(t, strings.TrimSpace(why), "%s: an exemption needs a reason", name)
	}
}

func TestCrossTenantToolDenial(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	toolSide := newToolStack(t, stack)
	before := [2]string{stack.snapshot(stack.orgs[0]), stack.snapshot(stack.orgs[1])}

	registeredTools := toolSide.registry.Tools()
	registered := make([]string, 0, len(registeredTools))
	for _, tool := range registeredTools {
		registered = append(registered, tool.Name)
	}
	for _, org := range stack.orgs {
		listed := slices.Clone(toolSide.mcpToolNames[org.label])
		slices.Sort(listed)
		assert.Equal(t, registered, listed, "MCP tools/list shows every registered tool to organization %s, so none escapes the attack", org.label)
	}

	cases := toolCases()
	t.Run("attacks", func(t *testing.T) {
		for _, tool := range toolSide.registry.Tools() {
			attackCase, ok := cases[tool.Name]
			if !ok {
				continue
			}
			for _, transport := range toolSide.transports {
				for direction := range stack.orgs {
					caller, victim := stack.orgs[direction], stack.orgs[1-direction]
					for attackNumber, attack := range attackCase.inputs(caller, victim) {
						name := tool.Name + " " + transport.name + " " + caller.label + " names " + victim.label + " #" + string(rune('1'+attackNumber))
						t.Run(name, func(t *testing.T) {
							t.Parallel()
							attack.arguments = strings.ReplaceAll(attack.arguments, attackKeyPlaceholder, "attack-"+strings.ReplaceAll(name, " ", "-"))
							got := transport.call(t.Context(), caller, tool.Name, attack.arguments)
							assertToolIsolated(t, attackCase, attack, got, caller, victim)
						})
					}
				}
			}
		}
	})

	assert.Equal(t, before[0], stack.snapshot(stack.orgs[0]), "organization A is unchanged by B's tool calls")
	assert.Equal(t, before[1], stack.snapshot(stack.orgs[1]), "organization B is unchanged by A's tool calls")
}
