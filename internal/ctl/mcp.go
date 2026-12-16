package ctl

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/version"
)

// Environment variables of "concordctl mcp".
const (
	EnvMCPURL = "CONCORD_MCP_URL"
	EnvMCPKey = "CONCORD_MCP_KEY"
)

// legacyProtocolVersions are the handshake-era MCP versions the stdio side
// negotiates.
var legacyProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// maxBridgeTools bounds the tools mirrored from the remote server.
const maxBridgeTools = 256

// IO bundles the process streams and environment of a command.
type IO struct {
	// Stdin is read by commands that consume input (mcp).
	Stdin io.Reader
	// Stdout receives command output.
	Stdout io.Writer
	// Stderr receives diagnostics.
	Stderr io.Writer
	// LookupEnv reads an environment variable.
	LookupEnv func(string) (string, bool)
	// HTTPClient, when set, replaces the HTTP client of the bridge and of
	// import-report (tests).
	HTTPClient *http.Client
	// Deliverability, when set, replaces the network of the deliverability
	// checks (tests).
	Deliverability *DeliverabilityDeps
	// PromptSecret, when set, replaces the terminal prompt for a password
	// of "mailbox import" (tests).
	PromptSecret func(prompt string) (string, error)
	// ImportTLS, when set, is the TLS configuration of the IMAP connections
	// of "mailbox import" (tests trust a private CA).
	ImportTLS *tls.Config
	// ImportBackoff, when set, replaces the retry schedule of "mailbox
	// import" (tests).
	ImportBackoff *mailimport.Backoff
}

const mcpUsage = `Usage: concordctl mcp

Serves MCP over stdio and forwards every request to the remote Concord MCP
server (Streamable HTTP). Configuration comes from the environment:

  CONCORD_MCP_URL  remote endpoint, for example https://mcp.concord.example/mcp
  CONCORD_MCP_KEY  a concord_mcp_ (or concord_live_) key; never logged

Plain http:// is accepted only for localhost.
`

func runMCP(ctx context.Context, args []string, sio IO) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(sio.Stderr)
	fs.Usage = func() { printText(sio.Stderr, mcpUsage) }
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		printText(sio.Stderr, fmt.Sprintf("concordctl mcp: unexpected argument %q\n", fs.Arg(0)))
		return ExitUsage
	}
	endpoint, key, err := bridgeConfig(sio.LookupEnv)
	if err != nil {
		printText(sio.Stderr, "concordctl mcp: "+err.Error()+"\n")
		return ExitUsage
	}
	log := slog.New(slog.NewTextHandler(sio.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := bridge(ctx, endpoint, key, sio, log); err != nil && !errors.Is(err, context.Canceled) {
		printText(sio.Stderr, "concordctl mcp: "+err.Error()+"\n")
		return ExitError
	}
	return ExitOK
}

// bridgeConfig reads and validates CONCORD_MCP_URL and CONCORD_MCP_KEY. Errors
// never contain the key.
func bridgeConfig(lookup func(string) (string, bool)) (endpoint, key string, err error) {
	raw, _ := lookup(EnvMCPURL)
	key, _ = lookup(EnvMCPKey)
	if raw == "" {
		return "", "", errors.New(EnvMCPURL + " is not set")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return "", "", errors.New(EnvMCPURL + " must be an absolute https URL")
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopback(parsed.Hostname()) {
			return "", "", errors.New(EnvMCPURL + " must use https (http is allowed only for localhost)")
		}
	default:
		return "", "", errors.New(EnvMCPURL + " must be an absolute https URL")
	}
	if key == "" {
		return "", "", errors.New(EnvMCPKey + " is not set")
	}
	k, err := authn.Parse(key)
	if err != nil || (k.Kind() != authn.KindMCP && k.Kind() != authn.KindLive) {
		return "", "", errors.New(EnvMCPKey + " must be a concord_mcp_ or concord_live_ key")
	}
	return parsed.String(), key, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// bearerTransport adds the key to every request to the remote server only.
type bearerTransport struct {
	base http.RoundTripper
	key  string
	host string
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != t.host {
		return nil, fmt.Errorf("concordctl mcp: refusing to send credentials to %s", r.URL.Host)
	}
	r = r.Clone(r.Context())
	authn.SetBearerToken(r.Header, t.key)
	return t.base.RoundTrip(r) //nolint:wrapcheck // transport errors pass through unchanged
}

func newBridgeClient(sio IO, endpoint, key string) *http.Client {
	host := endpoint
	if u, err := url.Parse(endpoint); err == nil { // validated by bridgeConfig
		host = u.Host
	}
	base := http.RoundTripper(&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	})
	if sio.HTTPClient != nil && sio.HTTPClient.Transport != nil {
		base = sio.HTTPClient.Transport
	}
	// No overall timeout: responses are SSE streams that last as long as a
	// tool call (and any confirmation the user is asked for).
	return &http.Client{
		Transport: bearerTransport{base: base, key: key, host: host},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("concordctl mcp: redirects are not followed")
		},
	}
}

// bridge connects to the remote server, mirrors its tools on a local stdio
// server, and forwards tool calls and elicitation requests until stdin closes
// or ctx is canceled.
func bridge(ctx context.Context, endpoint, key string, sio IO, log *slog.Logger) error {
	impl := &mcp.Implementation{Name: "concordctl", Version: version.Get().Version}
	local := newLocalSession()
	remote := mcp.NewClient(impl, &mcp.ClientOptions{
		Logger: log,
		// Elicitation (recipient confirmation) is forwarded to the local
		// client. When the local client cannot elicit, the bridge answers
		// with codeElicitationUnsupported, which makes the remote server
		// require the explicit "confirm" argument instead; any other failure
		// makes the remote server refuse the send.
		ElicitationHandler: elicitationHandler(local, log),
	})
	remoteSession, err := remote.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: newBridgeClient(sio, endpoint, key), DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", endpoint, err)
	}
	defer closeQuietly(remoteSession)

	server := mcp.NewServer(impl, &mcp.ServerOptions{
		Logger: log, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		// Relaying the remote server's elicitation needs server-initiated
		// requests during a tool call, which protocol 2026-07-28 replaced
		// with multi round-trip requests; the remote server (stateful
		// Streamable HTTP) speaks the handshake-era versions too.
		SupportedProtocolVersions: legacyProtocolVersions,
	})
	n := 0
	for t, err := range remoteSession.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("listing remote tools: %w", err)
		}
		n++
		if n > maxBridgeTools {
			break
		}
		server.AddTool(t, forward(remoteSession, t.Name))
	}

	serverSession, err := server.Connect(ctx, &mcp.IOTransport{Reader: io.NopCloser(sio.Stdin), Writer: nopWriteCloser{sio.Stdout}}, nil)
	if err != nil {
		return fmt.Errorf("serving stdio: %w", err)
	}
	local.set(serverSession)
	done := make(chan error, 1)
	go func() { done <- serverSession.Wait() }()
	select {
	case err := <-done:
		return ignoreClosed(err)
	case <-ctx.Done():
		closeQuietly(serverSession)
		return ignoreClosed(<-done)
	}
}

// localSession is the stdio session the bridge serves, set once it is
// connected. The local client can send a tool call as soon as the stdio
// server starts, before Connect returns, so the remote server may ask for a
// confirmation while the session is still unknown. Answering "cannot elicit"
// in that gap would let the remote server accept a bare "confirm" argument
// instead of asking the human, so elicitation waits for the session.
type localSession struct {
	ready   chan struct{}
	session *mcp.ServerSession
}

func newLocalSession() *localSession { return &localSession{ready: make(chan struct{})} }

// set records the connected session; it is called once.
func (l *localSession) set(session *mcp.ServerSession) {
	l.session = session
	close(l.ready)
}

// wait returns the session once it is set. Errors: ctx's, when it ends
// first; the caller then fails closed.
func (l *localSession) wait(ctx context.Context) (*mcp.ServerSession, error) {
	select {
	case <-l.ready:
		return l.session, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the local session: %w", ctx.Err())
	}
}

// elicitationHandler forwards the remote server's confirmation requests to
// the local client. Only a connected local client that did not advertise
// elicitation gets codeElicitationUnsupported; every other failure is an
// error, which the remote server treats as a refused send.
func elicitationHandler(local *localSession, log *slog.Logger) func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	return func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		session, err := local.wait(ctx)
		if err != nil {
			return nil, err
		}
		if !localCanElicit(session.InitializeParams(), req.Params) {
			return nil, &jsonrpc.Error{Code: codeElicitationUnsupported, Message: "local client does not support elicitation"}
		}
		res, err := session.Elicit(ctx, req.Params)
		if err != nil {
			log.WarnContext(ctx, "elicitation not forwarded", "error", err)
			return nil, fmt.Errorf("forwarding elicitation: %w", err)
		}
		return res, nil
	}
}

// codeElicitationUnsupported mirrors mcpserver.CodeElicitationUnsupported:
// the JSON-RPC error code that tells the server the prompt cannot be shown.
const codeElicitationUnsupported = -32050

// localCanElicit reports whether the local client advertised the elicitation
// mode p asks for (form when unset; a capability with neither form nor url
// means form).
func localCanElicit(ip *mcp.InitializeParams, p *mcp.ElicitParams) bool {
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return false
	}
	caps := ip.Capabilities.Elicitation
	if p != nil && p.Mode == "url" {
		return caps.URL != nil
	}
	return caps.Form != nil || caps.URL == nil
}

func ignoreClosed(err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, mcp.ErrConnectionClosed) {
		return nil
	}
	return fmt.Errorf("stdio session: %w", err)
}

// forward relays one tool's calls to the remote session unchanged.
func forward(rs *mcp.ClientSession, name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args any
		if req.Params != nil && len(req.Params.Arguments) > 0 {
			args = req.Params.Arguments
		}
		res, err := rs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return nil, fmt.Errorf("calling remote tool: %w", err)
		}
		return res, nil
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// closeQuietly closes c during shutdown, when a close error changes nothing.
func closeQuietly(c io.Closer) {
	if err := c.Close(); err != nil {
		return
	}
}

// printText writes s; a closed stderr leaves nothing else to report to.
func printText(w io.Writer, s string) {
	if _, err := io.WriteString(w, s); err != nil {
		return
	}
}
