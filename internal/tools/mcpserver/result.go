package mcpserver

import (
	"context"
	"encoding/json"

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

// sessionConfirmer asks the MCP client's user through form elicitation.
type sessionConfirmer struct {
	session *mcp.ServerSession
}

// Confirm implements tools.Confirmer. Clients without elicitation support,
// and elicitation failures, report ConfirmUnsupported so the explicit
// "confirm" argument is required instead.
func (c sessionConfirmer) Confirm(ctx context.Context, message string) tools.Confirmation {
	if c.session == nil {
		return tools.ConfirmUnsupported
	}
	ip := c.session.InitializeParams()
	if ip == nil || ip.Capabilities == nil || ip.Capabilities.Elicitation == nil {
		return tools.ConfirmUnsupported
	}
	res, err := c.session.Elicit(ctx, &mcp.ElicitParams{Mode: "form", Message: message, RequestedSchema: confirmSchema})
	if err != nil {
		return tools.ConfirmUnsupported
	}
	if res.Action == "accept" {
		if v, ok := res.Content["confirm"].(bool); ok && v {
			return tools.ConfirmAccepted
		}
	}
	return tools.ConfirmDeclined
}
