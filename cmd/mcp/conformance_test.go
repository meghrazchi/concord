//go:build conformance

// MCP conformance of concord-mcp against a reference client.
//
// The reference client is the official Go SDK client
// (github.com/modelcontextprotocol/go-sdk, pinned in go.mod), the same SDK the
// server is built on, so the server is checked by an independent client
// implementation of the Streamable HTTP transport, not by its own handlers.
// The server under test is the real concord-mcp wiring (setup and the shared
// service bootstrap) on a real listener, talking ConnectRPC to a fake Mail
// Core. Nothing here needs the network beyond the loopback interface.
//
// Run it with `make mcp-conformance` (docs/TESTING.md).
package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

const (
	conformancePublicURL           = "http://mcp.conformance.test"
	conformanceAuthorizationIssuer = "http://console.conformance.test"
	conformanceBudget              = 2
	// conformanceInitializeBody is a raw initialize request for the HTTP-level checks.
	conformanceInitializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`
)

// conformanceServer is a running concord-mcp and the fake core behind it.
type conformanceServer struct {
	core *toolstest.Core
	url  string
}

// startConformanceServer runs the real concord-mcp on a loopback listener and
// stops it (exit code ExitOK) when the test ends.
func startConformanceServer(t *testing.T) *conformanceServer {
	t.Helper()
	core := toolstest.NewCore()
	core.Seed()
	core.Budget = conformanceBudget
	coreServer := core.Serve(t)

	var cfg Config
	require.NoError(t, config.Load(&cfg, config.WithDefaults(map[string]string{"SERVICE_NAME": "concord-mcp"}),
		config.WithEnvironment(map[string]string{
			"CONCORD_ENV":                      "dev",
			"CONCORD_HTTP_ADDR":                "127.0.0.1:0",
			"CONCORD_ADMIN_ADDR":               "localhost:0",
			"CONCORD_SHUTDOWN_DRAIN_DELAY":     "0s",
			"CONCORD_CORE_URL":                 coreServer.URL,
			"CONCORD_MCP_PUBLIC_URL":           conformancePublicURL,
			"CONCORD_MCP_AUTHORIZATION_SERVER": conformanceAuthorizationIssuer,
		})))

	ctx, stop := context.WithCancel(t.Context())
	listening := make(chan net.Addr, 1)
	exited := make(chan int, 1)
	go func() {
		exited <- service.RunProgram(ctx, service.Program{
			Name: "concord-mcp", Stdout: io.Discard,
			OnListening: func(public, _ net.Addr) { listening <- public },
		}, cfg.Base, setup(cfg))
	}()
	t.Cleanup(func() {
		stop()
		assert.Equal(t, service.ExitOK, <-exited, "concord-mcp shuts down cleanly")
	})
	select {
	case addr := <-listening:
		return &conformanceServer{core: core, url: "http://" + addr.String()}
	case code := <-exited:
		t.Fatalf("concord-mcp exited with %d before listening", code)
		return nil
	}
}

// bearerTransport adds the bearer token to every request of the reference client.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	authn.SetBearerToken(r.Header, b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect opens an MCP session with the reference client.
func (s *conformanceServer) connect(t *testing.T, token string) (*mcp.ClientSession, error) {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "conformance-reference-client", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   s.url + mcpserver.MCPPath,
		HTTPClient: &http.Client{Transport: bearerTransport{token: token}},
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

func (s *conformanceServer) mustConnect(t *testing.T, token string) *mcp.ClientSession {
	t.Helper()
	session, err := s.connect(t, token)
	require.NoError(t, err)
	return session
}

// httpReply is a raw HTTP response.
type httpReply struct {
	status int
	header http.Header
	body   []byte
}

// rawRequest sends one HTTP request outside the reference client, for the
// cases a conforming client never produces (no credential, a foreign session).
func (s *conformanceServer) rawRequest(t *testing.T, method, path, token string, extra map[string]string, body string) httpReply {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.url+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		authn.SetBearerToken(req.Header, token)
	}
	for name, value := range extra {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return httpReply{status: resp.StatusCode, header: resp.Header, body: raw}
}

func conformanceSendArguments(recipients int) map[string]any {
	to := make([]any, recipients)
	for i := range to {
		to[i] = "agent-recipient@example.net"
	}
	return map[string]any{
		"from": "app@example.com", "to": to, "subject": "conformance", "text": "hello",
		"idempotency_key": "conformance-" + time.Now().Format(time.RFC3339Nano),
	}
}

// toolErrorOf decodes the typed error of a tool result (docs/MCP_AND_TOOLS.md).
func toolErrorOf(t *testing.T, result *mcp.CallToolResult) (reasonCode string, retryAfterSeconds int) {
	t.Helper()
	require.True(t, result.IsError)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	var typed struct {
		Reason     string `json:"reason"`
		Fix        string `json:"fix"`
		RetryAfter int    `json:"retry_after"`
	}
	require.NoError(t, json.Unmarshal([]byte(text.Text), &typed))
	assert.NotEmpty(t, typed.Fix, "a typed error tells the agent how to fix it")
	return typed.Reason, typed.RetryAfter
}

// dnsReadToolNames lists, in registry order, the tools a credential holding
// only the dns:read scope may see. Every scope-filtered expectation below
// reads it, so adding a dns:read tool means updating this one list.
var dnsReadToolNames = []string{"domains.get", "domains.get_dns_plan", "domains.verify_dns"}

//nolint:paralleltest // subtests share one server and spend its send budget in order
func TestMCPConformance(t *testing.T) {
	server := startConformanceServer(t)
	fullKey := server.core.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...)

	t.Run("initialize negotiates the protocol and advertises tools", func(t *testing.T) {
		session := server.mustConnect(t, fullKey)
		initialized := session.InitializeResult()
		require.NotNil(t, initialized)
		assert.Equal(t, "concord", initialized.ServerInfo.Name)
		assert.NotEmpty(t, initialized.ProtocolVersion)
		require.NotNil(t, initialized.Capabilities.Tools, "tools capability")
		assert.Nil(t, initialized.Capabilities.Resources, "resources are not offered")
		assert.Contains(t, initialized.Instructions, "untrusted_content")
		assert.NotEmpty(t, session.ID(), "the server issues a session")
		require.NoError(t, session.Ping(t.Context(), nil))
	})

	t.Run("tools/list returns valid schemas", func(t *testing.T) {
		session := server.mustConnect(t, fullKey)
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		require.NotEmpty(t, listed.Tools)
		for _, tool := range listed.Tools {
			assert.NotEmpty(t, tool.Description, tool.Name)
			for label, schema := range map[string]any{"input": tool.InputSchema, "output": tool.OutputSchema} {
				require.NotNil(t, schema, "%s %s schema", tool.Name, label)
				assertResolvableObjectSchema(t, tool.Name+" "+label, schema)
			}
		}
	})

	t.Run("tools/list shows only the tools the credential's scopes allow", func(t *testing.T) {
		session := server.mustConnect(t, server.core.AddKey(t, authn.KindMCP, "dns:read"))
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		names := make([]string, 0, len(listed.Tools))
		for _, tool := range listed.Tools {
			names = append(names, tool.Name)
		}
		assert.Equal(t, dnsReadToolNames, names)

		_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: map[string]any{}})
		require.Error(t, err, "a hidden tool cannot be called")
	})

	t.Run("tools/call success returns structured content that matches the output schema", func(t *testing.T) {
		session := server.mustConnect(t, fullKey)
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		var outputSchema any
		for _, tool := range listed.Tools {
			if tool.Name == "domains.get_dns_plan" {
				outputSchema = tool.OutputSchema
			}
		}
		require.NotNil(t, outputSchema)

		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "domains.get_dns_plan", Arguments: map[string]any{"domain": "example.org"},
		})
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.NotNil(t, result.StructuredContent)
		require.NotEmpty(t, result.Content, "text content mirrors the structured content for clients that ignore it")
		text, ok := result.Content[0].(*mcp.TextContent)
		require.True(t, ok)
		// Validate the JSON text, not result.StructuredContent: the SDK client
		// (v1.9.0) decodes the structured content into strings for numbers,
		// although the server sent numbers on the wire.
		var output any
		require.NoError(t, json.Unmarshal([]byte(text.Text), &output))
		assert.NoError(t, resolveSchema(t, outputSchema).Validate(output), "the output matches the advertised output schema")
	})

	t.Run("tools/call failures are typed errors, not protocol errors", func(t *testing.T) {
		session := server.mustConnect(t, fullKey)

		invalid, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "suppressions.check", Arguments: map[string]any{"email": 7},
		})
		require.NoError(t, err)
		reasonCode, _ := toolErrorOf(t, invalid)
		assert.Equal(t, "INVALID_ARGUMENT", reasonCode)

		missing, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "messages.get_status", Arguments: map[string]any{"message_id": "msg_missing"},
		})
		require.NoError(t, err)
		reasonCode, _ = toolErrorOf(t, missing)
		assert.Equal(t, "NOT_FOUND", reasonCode)

		_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "no.such_tool", Arguments: map[string]any{}})
		require.Error(t, err, "an unknown tool is a protocol error")
	})

	t.Run("budget exhaustion is the typed QUOTA_EXCEEDED error with a retry time", func(t *testing.T) {
		session := server.mustConnect(t, fullKey)
		sent, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "send.transactional", Arguments: conformanceSendArguments(conformanceBudget),
		})
		require.NoError(t, err)
		require.False(t, sent.IsError)

		refused, err := session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "send.transactional", Arguments: conformanceSendArguments(1),
		})
		require.NoError(t, err)
		reasonCode, retryAfter := toolErrorOf(t, refused)
		assert.Equal(t, "QUOTA_EXCEEDED", reasonCode)
		assert.Positive(t, retryAfter)
	})

	t.Run("a call without a valid credential gets 401 and the metadata pointer", func(t *testing.T) {
		const challenge = `resource_metadata="` + conformancePublicURL + `/.well-known/oauth-protected-resource/mcp"`
		for name, token := range map[string]string{
			"no bearer":     "",
			"unknown key":   toolstest.NewKey(t, authn.KindMCP),
			"smtp key":      server.core.AddKey(t, authn.KindSMTP, "dns:read"),
			"malformed":     "not-a-key",
			"revoked key":   revokedKey(t, server),
			"oauth refresh": "concord_ort_aaaaaaaaaaaa_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		} {
			reply := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, token, nil, conformanceInitializeBody)
			assert.Equal(t, http.StatusUnauthorized, reply.status, name)
			assert.Contains(t, reply.header.Get("WWW-Authenticate"), challenge, name)
			assert.True(t, strings.HasPrefix(reply.header.Get("WWW-Authenticate"), "Bearer"), name)
		}

		_, err := server.connect(t, "")
		require.Error(t, err, "the reference client cannot connect without a credential")
	})

	t.Run("the 401 metadata pointer leads to protected resource metadata", func(t *testing.T) {
		for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
			reply := server.rawRequest(t, http.MethodGet, path, "", nil, "")
			require.Equal(t, http.StatusOK, reply.status, path)
			var metadata struct {
				Resource               string   `json:"resource"`
				AuthorizationServers   []string `json:"authorization_servers"`
				BearerMethodsSupported []string `json:"bearer_methods_supported"`
				ScopesSupported        []string `json:"scopes_supported"`
			}
			require.NoError(t, json.Unmarshal(reply.body, &metadata))
			assert.Equal(t, conformancePublicURL+mcpserver.MCPPath, metadata.Resource)
			assert.Equal(t, []string{conformanceAuthorizationIssuer}, metadata.AuthorizationServers)
			assert.Equal(t, []string{"header"}, metadata.BearerMethodsSupported)
			assert.Contains(t, metadata.ScopesSupported, "send:tx")
		}
	})

	t.Run("an OAuth access token issued for this resource calls tools", func(t *testing.T) {
		token := server.core.AddAccessToken(t, conformancePublicURL+mcpserver.MCPPath, "grant-conformance", "dns:read")
		session := server.mustConnect(t, token)
		listed, err := session.ListTools(t.Context(), nil)
		require.NoError(t, err)
		assert.Len(t, listed.Tools, len(dnsReadToolNames))

		otherResource := server.core.AddAccessToken(t, "http://other.conformance.test/mcp", "grant-other", "dns:read")
		reply := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, otherResource, nil, conformanceInitializeBody)
		assert.Equal(t, http.StatusUnauthorized, reply.status, "a token for another resource is refused")
	})

	t.Run("a foreign Origin is refused", func(t *testing.T) {
		reply := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, fullKey,
			map[string]string{"Origin": "https://evil.example"}, conformanceInitializeBody)
		assert.Equal(t, http.StatusForbidden, reply.status)
	})

	t.Run("sessions are bound to their credential and end on DELETE", func(t *testing.T) {
		owner := server.core.AddKey(t, authn.KindMCP, "dns:read")
		other := server.core.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...)
		opened := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, owner, nil, conformanceInitializeBody)
		require.Equal(t, http.StatusOK, opened.status)
		sessionID := opened.header.Get("Mcp-Session-Id")
		require.NotEmpty(t, sessionID)
		sessionHeader := map[string]string{"Mcp-Session-Id": sessionID, "MCP-Protocol-Version": "2025-06-18"}
		const listRequest = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`

		hijack := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, other, sessionHeader, listRequest)
		assert.Equal(t, http.StatusForbidden, hijack.status, "another credential cannot use the session")

		unknown := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, owner,
			map[string]string{"Mcp-Session-Id": "no-such-session", "MCP-Protocol-Version": "2025-06-18"}, listRequest)
		assert.Equal(t, http.StatusNotFound, unknown.status, "an unknown session ID is 404 so the client re-initializes")

		ended := server.rawRequest(t, http.MethodDelete, mcpserver.MCPPath, owner, sessionHeader, "")
		assert.Less(t, ended.status, 300, "the owner can end the session")
		afterDelete := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, owner, sessionHeader, listRequest)
		assert.Equal(t, http.StatusNotFound, afterDelete.status, "an ended session is gone")
	})

	t.Run("an unsupported MCP-Protocol-Version header is a 400", func(t *testing.T) {
		opened := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, fullKey, nil, conformanceInitializeBody)
		require.Equal(t, http.StatusOK, opened.status)
		reply := server.rawRequest(t, http.MethodPost, mcpserver.MCPPath, fullKey, map[string]string{
			"Mcp-Session-Id":       opened.header.Get("Mcp-Session-Id"),
			"MCP-Protocol-Version": "1999-01-01",
		}, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		assert.Equal(t, http.StatusBadRequest, reply.status)
	})
}

// revokedKey returns a key the core knew and then revoked.
func revokedKey(t *testing.T, server *conformanceServer) string {
	t.Helper()
	key := server.core.AddKey(t, authn.KindMCP, "dns:read")
	server.core.Revoke(key)
	return key
}

// resolveSchema compiles a JSON Schema received from the server.
func resolveSchema(t *testing.T, schema any) *jsonschema.Resolved {
	t.Helper()
	raw, err := json.Marshal(schema)
	require.NoError(t, err)
	var parsed jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &parsed))
	resolved, err := parsed.Resolve(nil)
	require.NoError(t, err)
	return resolved
}

// assertResolvableObjectSchema checks that a tool schema compiles and
// describes a JSON object, as the MCP specification requires.
func assertResolvableObjectSchema(t *testing.T, label string, schema any) {
	t.Helper()
	raw, err := json.Marshal(schema)
	require.NoError(t, err, label)
	var parsed jsonschema.Schema
	require.NoError(t, json.Unmarshal(raw, &parsed), label)
	assert.Equal(t, "object", parsed.Type, label)
	_, err = parsed.Resolve(nil)
	assert.NoError(t, err, label)
}
