package mcpserver_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clientip"
	"github.com/meghrazchi/concord/internal/tools"
	"github.com/meghrazchi/concord/internal/tools/mcpserver"
	"github.com/meghrazchi/concord/internal/tools/toolstest"
)

// recorder notes the client address of every request to the core.
type recorder struct {
	next *http.Client
	mu   sync.Mutex
	seen []string
}

func (r *recorder) Do(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.seen = append(r.seen, req.Header.Get(clientip.Header))
	r.mu.Unlock()
	return r.next.Do(req)
}

type spoofing struct{ base http.RoundTripper }

func (s spoofing) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(clientip.Header, "198.51.100.1")
	return s.base.RoundTrip(r)
}

// Every core call made for a tool call carries the caller's real address,
// which the core checks against the organization's IP allowlist.
func TestToolCallsForwardTheClientAddress(t *testing.T) {
	t.Parallel()
	fake := toolstest.NewCore()
	fake.Seed()
	coreSrv := fake.Serve(t)
	calls := &recorder{next: coreSrv.Client()}
	core := tools.NewCore(clientip.Forward(calls), coreSrv.URL)
	reg, err := tools.NewDefaultRegistry(core)
	require.NoError(t, err)
	server, err := mcpserver.New(mcpserver.Config{PublicURL: "https://mcp.concord.example/"},
		tools.NewInvoker(reg, core.Audit, tools.InvokerOptions{}), tools.NewAuthenticator(core.Credentials, nil), nil)
	require.NoError(t, err)
	mux := http.NewServeMux()
	server.Mount(mux)
	srv := httptest.NewServer(clientip.Middleware(nil, mux))
	t.Cleanup(srv.Close)

	key := fake.AddKey(t, authn.KindMCP, toolstest.AllToolScopes...)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{key: key, base: spoofing{srv.Client().Transport}}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	_, err = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "domains.get_dns_plan", Arguments: map[string]any{"domain": "example.org"}})
	require.NoError(t, err)

	calls.mu.Lock()
	defer calls.mu.Unlock()
	require.NotEmpty(t, calls.seen)
	for _, address := range calls.seen {
		assert.Equal(t, "127.0.0.1", address)
	}
}
