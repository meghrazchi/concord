package ctl_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

// remote starts a fake core and a real MCP server in front of it.
func remote(t *testing.T) (*toolstest.Core, string) {
	t.Helper()
	fake := toolstest.NewCore()
	fake.Seed()
	coreSrv := fake.Serve(t)
	core := tools.NewCore(http.DefaultClient, coreSrv.URL)
	reg, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	inv := tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{})
	s, err := mcpserver.New(mcpserver.Config{PublicURL: "https://mcp.concord.example"}, inv,
		tools.NewAuthenticator(core.Credentials, nil), nil)
	require.NoError(t, err)
	mux := http.NewServeMux()
	s.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fake, srv.URL + "/mcp"
}

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// syncBuffer is a goroutine-safe stderr sink that keeps every byte, so an
// assertion on it sees everything that was written.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMCPBridgeRoundTrip(t *testing.T) {
	t.Parallel()
	fake, url := remote(t)
	key := fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- ctl.RunIO(t.Context(), []string{"mcp"}, ctl.IO{
			Stdin: inR, Stdout: outW, Stderr: stderr,
			LookupEnv: envOf(map[string]string{ctl.EnvMCPURL: url, ctl.EnvMCPKey: key}),
		})
		_ = outW.Close()
	}()

	var prompts []string
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			prompts = append(prompts, req.Params.Message)
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	clientSession, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
	require.NoError(t, err)

	res, err := clientSession.ListTools(t.Context(), nil)
	require.NoError(t, err)
	// The bridge lists exactly the registry's tools (the key has every tool
	// scope), so adding a tool does not need this test changed.
	reg, err := tools.NewDefaultRegistry(tools.Core{})
	require.NoError(t, err)
	require.Len(t, res.Tools, len(reg.Tools()))
	for i, tt := range reg.Tools() {
		assert.Equal(t, tt.Name, res.Tools[i].Name)
	}

	call, err := clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: "suppressions.check", Arguments: map[string]any{"email": "gone@example.net"}})
	require.NoError(t, err)
	require.False(t, call.IsError)
	assert.Contains(t, call.Content[0].(*mcp.TextContent).Text, `"suppressed":true`)

	call, err = clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: "messages.get_status", Arguments: map[string]any{"message_id": "msg_404"}})
	require.NoError(t, err)
	assert.True(t, call.IsError)
	assert.Contains(t, call.Content[0].(*mcp.TextContent).Text, "NOT_FOUND")

	to := make([]string, 11)
	for i := range to {
		to[i] = fmt.Sprintf("u%d@example.net", i)
	}
	call, err = clientSession.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: map[string]any{
		"from": "app@example.com", "to": to, "subject": "Hi", "text": "Hello", "idempotency_key": "k",
	}})
	require.NoError(t, err)
	require.False(t, call.IsError, call.Content[0].(*mcp.TextContent).Text)
	require.Len(t, prompts, 1, "elicitation forwarded to the local client")
	assert.Contains(t, prompts[0], "11 recipients")
	assert.Len(t, fake.Sends(), 1)

	require.NoError(t, clientSession.Close())
	_ = inW.Close()
	assert.Equal(t, ctl.ExitOK, <-done)
	assert.NotContains(t, stderr.String(), key, "the key is never printed")
}

func TestMCPBridgeConfigErrors(t *testing.T) {
	t.Parallel()
	mcpKey := toolstest.NewKey(t, authn.KindMCP)
	smtpKey := toolstest.NewKey(t, authn.KindSMTP)
	cases := []struct {
		name string
		env  map[string]string
		args []string
		code int
		msg  string
	}{
		{"no url", map[string]string{ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitUsage, "CONCORD_MCP_URL is not set"},
		{"no key", map[string]string{ctl.EnvMCPURL: "https://mcp.example/mcp"}, nil, ctl.ExitUsage, "CONCORD_MCP_KEY is not set"},
		{"plain http", map[string]string{ctl.EnvMCPURL: "http://mcp.example/mcp", ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitUsage, "https"},
		{"relative", map[string]string{ctl.EnvMCPURL: "/mcp", ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitUsage, "absolute"},
		{"userinfo", map[string]string{ctl.EnvMCPURL: "https://u:p@mcp.example/mcp", ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitUsage, "absolute"},
		{"ftp", map[string]string{ctl.EnvMCPURL: "ftp://mcp.example/mcp", ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitUsage, "absolute"},
		{"smtp key", map[string]string{ctl.EnvMCPURL: "https://mcp.example/mcp", ctl.EnvMCPKey: smtpKey}, nil, ctl.ExitUsage, "concord_mcp_"},
		{"garbage key", map[string]string{ctl.EnvMCPURL: "https://mcp.example/mcp", ctl.EnvMCPKey: "secret-value"}, nil, ctl.ExitUsage, "concord_mcp_"},
		{"extra arg", nil, []string{"x"}, ctl.ExitUsage, "unexpected argument"},
		{"bad flag", nil, []string{"-nope"}, ctl.ExitUsage, "-nope"},
		{"help", nil, []string{"-h"}, ctl.ExitOK, "CONCORD_MCP_KEY"},
		{"unreachable", map[string]string{ctl.EnvMCPURL: "http://127.0.0.1:1/mcp", ctl.EnvMCPKey: mcpKey}, nil, ctl.ExitError, "connecting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			code := ctl.RunIO(t.Context(), append([]string{"mcp"}, tc.args...), ctl.IO{
				Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, LookupEnv: envOf(tc.env),
			})
			assert.Equal(t, tc.code, code)
			assert.Contains(t, errOut.String(), tc.msg)
			assert.NotContains(t, errOut.String(), "secret-value")
			assert.NotContains(t, errOut.String(), mcpKey)
		})
	}
}

func TestMCPBridgeRejectedKey(t *testing.T) {
	t.Parallel()
	_, url := remote(t)
	var errOut bytes.Buffer
	key := toolstest.NewKey(t, authn.KindMCP)
	code := ctl.RunIO(t.Context(), []string{"mcp"}, ctl.IO{
		Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: &errOut,
		LookupEnv: envOf(map[string]string{ctl.EnvMCPURL: url, ctl.EnvMCPKey: key}),
	})
	assert.Equal(t, ctl.ExitError, code)
	assert.NotContains(t, errOut.String(), key)
}

func TestMCPBridgeStopsOnCancel(t *testing.T) {
	t.Parallel()
	fake, url := remote(t)
	key := fake.AddKey(t, authn.KindMCP, "dns:read")
	ctx, cancel := context.WithCancel(t.Context())
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close() })
	done := make(chan int, 1)
	go func() {
		done <- ctl.RunIO(ctx, []string{"mcp"}, ctl.IO{
			Stdin: inR, Stdout: io.Discard, Stderr: io.Discard,
			LookupEnv: envOf(map[string]string{ctl.EnvMCPURL: url, ctl.EnvMCPKey: key}),
		})
	}()
	// Wait until the bridge is connected (it has authenticated at the core).
	for fake.AuthCalls() == 0 {
		select {
		case code := <-done:
			t.Fatalf("bridge exited early with %d", code)
		default:
		}
	}
	cancel()
	assert.Equal(t, ctl.ExitOK, <-done)
}

func TestUsageListsMCP(t *testing.T) {
	t.Parallel()
	_, out, _ := run(t, "help")
	assert.Contains(t, out, "mcp ")
}

// startBridge runs "concordctl mcp" against url and connects a local client
// with opts over stdio.
func startBridge(t *testing.T, url, key string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- ctl.RunIO(t.Context(), []string{"mcp"}, ctl.IO{
			Stdin: inR, Stdout: outW, Stderr: io.Discard,
			LookupEnv: envOf(map[string]string{ctl.EnvMCPURL: url, ctl.EnvMCPKey: key}),
		})
		_ = outW.Close()
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "1"}, opts)
	cs, err := client.Connect(t.Context(), &mcp.IOTransport{Reader: outR, Writer: inW}, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cs.Close()
		_ = inW.Close()
		<-done
	})
	return cs
}

func TestMCPBridgeElicitation(t *testing.T) {
	t.Parallel()
	recipients := make([]string, 11)
	for i := range recipients {
		recipients[i] = fmt.Sprintf("u%d@example.net", i)
	}
	failing := &mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return nil, errors.New("prompt crashed")
	}}
	cases := []struct {
		name    string
		opts    *mcp.ClientOptions
		confirm bool
		want    string
		sends   int
	}{
		{"local client cannot elicit", nil, false, "CONFIRMATION_REQUIRED", 0},
		{"local client cannot elicit, confirmed", nil, true, "", 1},
		{"local elicitation fails closed", failing, true, "UNAVAILABLE", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake, url := remote(t)
			cs := startBridge(t, url, fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...), tc.opts)
			args := map[string]any{"from": "app@example.com", "to": recipients, "subject": "Hi", "text": "Hello", "idempotency_key": "k"}
			if tc.confirm {
				args["confirm"] = true
			}
			call, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "send.transactional", Arguments: args})
			require.NoError(t, err)
			text := call.Content[0].(*mcp.TextContent).Text
			if tc.want == "" {
				require.False(t, call.IsError, text)
			} else {
				require.True(t, call.IsError)
				assert.Contains(t, text, tc.want)
			}
			assert.Len(t, fake.Sends(), tc.sends)
		})
	}
}
