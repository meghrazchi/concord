package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/meghrazchi/concord/internal/tools"
)

// errorPayload is the text content of a tool error.
type errorPayload struct {
	IsError    bool   `json:"is_error"`
	Reason     string `json:"reason"`
	Fix        string `json:"fix"`
	RetryAfter int    `json:"retry_after,omitempty"`
}

// ResultToMCP converts an invoker result: success carries the output as
// structured content and as JSON text; an error sets isError and carries
// {"is_error": true, "reason", "fix", "retry_after"} as JSON text.
func ResultToMCP(res tools.Result) *mcp.CallToolResult {
	if res.IsError {
		b, err := json.Marshal(errorPayload{IsError: true, Reason: string(res.Reason), Fix: res.Fix, RetryAfter: res.RetryAfter})
		if err != nil {
			b = []byte(`{"is_error":true,"reason":"INTERNAL"}`)
		}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
	}
	b, err := json.Marshal(res.Content)
	if err != nil {
		return ResultToMCP(tools.ErrorResult(tools.NewToolError(tools.ReasonInternal, "")))
	}
	return &mcp.CallToolResult{
		Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
		StructuredContent: json.RawMessage(b),
	}
}

// confirmSchema is the elicitation form: one boolean.
var confirmSchema = json.RawMessage(`{"type":"object","properties":{"confirm":{"type":"boolean",` +
	`"title":"Send","description":"Check to send the message to all listed recipients."}},"required":["confirm"]}`)

// CodeElicitationUnsupported is the JSON-RPC error code a client (such as
// the concordctl stdio bridge) returns to an elicitation request it cannot
// show to a human. The server treats it like a client without elicitation
// support: the explicit "confirm" argument is required instead. Any other
// elicitation error fails the call closed.
const CodeElicitationUnsupported = -32050

// DefaultElicitTimeout bounds how long a confirmation prompt waits for the
// human; no answer in time counts as declined.
const DefaultElicitTimeout = 2 * time.Minute

// sessionConfirmer asks the MCP client's user through form elicitation.
type sessionConfirmer struct {
	session *mcp.ServerSession
	timeout time.Duration
}

// Confirm implements tools.Confirmer. Only a client that did not advertise
// form elicitation, or that answers with CodeElicitationUnsupported, gets
// ConfirmUnsupported (so the explicit "confirm" argument is accepted). A
// prompt left unanswered until the timeout is ConfirmDeclined; any other
// elicitation error is ConfirmFailed, and nothing is sent.
func (c sessionConfirmer) Confirm(ctx context.Context, message string) tools.Confirmation {
	if c.session == nil || !supportsFormElicitation(c.session.InitializeParams()) {
		return tools.ConfirmUnsupported
	}
	timeout := c.timeout
	if timeout <= 0 {
		timeout = DefaultElicitTimeout
	}
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := c.session.Elicit(ectx, &mcp.ElicitParams{Mode: "form", Message: message, RequestedSchema: confirmSchema})
	switch {
	case err == nil:
	case isUnsupportedElicitation(err):
		return tools.ConfirmUnsupported
	case ctx.Err() == nil && errors.Is(ectx.Err(), context.DeadlineExceeded):
		return tools.ConfirmDeclined
	default:
		return tools.ConfirmFailed
	}
	if res != nil && res.Action == "accept" {
		if v, ok := res.Content["confirm"].(bool); ok && v {
			return tools.ConfirmAccepted
		}
	}
	return tools.ConfirmDeclined
}

// supportsFormElicitation reports whether the client advertised form
// elicitation. A capability with neither form nor url means form (the
// spec's backward-compatible default).
func supportsFormElicitation(ip *mcp.InitializeParams) bool {
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return false
	}
	caps := ip.Capabilities.Elicitation
	return caps.Form != nil || caps.URL == nil
}

// isUnsupportedElicitation reports whether the client answered that it
// cannot show the prompt.
func isUnsupportedElicitation(err error) bool {
	var we *jsonrpc.Error
	return errors.As(err, &we) && we.Code == CodeElicitationUnsupported
}
