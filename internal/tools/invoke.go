package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/durationpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions (AuditService.RecordEvent action).
const (
	// ActionMCP is recorded for calls over MCP.
	ActionMCP = "mcp.tool_call"
	// ActionREST is recorded for POST /v1/tools/{name}:invoke.
	ActionREST = "rest.tool_invoke"
	// ReasonPending is the result_reason of the pre-send record a send tool
	// writes under the same action before it runs; the result record that
	// follows carries the final reason.
	ReasonPending reason.Reason = "PENDING"
)

// MaxInputBytes bounds the arguments of one call.
const MaxInputBytes = 1 << 20

// ConfirmRecipientThreshold is the recipient count above which a send needs
// confirmation (docs/MCP_AND_TOOLS.md §4.7).
const ConfirmRecipientThreshold = 10

// Confirmation is the outcome of asking a human to confirm a call.
type Confirmation int

// Confirmation outcomes.
const (
	// ConfirmUnsupported: the client cannot ask (no elicitation); the
	// explicit "confirm": true argument is required instead.
	ConfirmUnsupported Confirmation = iota
	// ConfirmAccepted: the human confirmed.
	ConfirmAccepted
	// ConfirmDeclined: the human declined or dismissed the prompt, or did
	// not answer in time.
	ConfirmDeclined
	// ConfirmFailed: the client supports confirmation but asking failed;
	// the call is refused (fail closed) and nothing is sent.
	ConfirmFailed
)

// Confirmer asks the human behind a client to confirm a call (MCP
// elicitation). Implementations return ConfirmUnsupported when the client
// cannot be asked.
type Confirmer interface {
	// Confirm shows message and reports the human's decision.
	Confirm(ctx context.Context, message string) Confirmation
}

// Invocation is one tool call handed to the Invoker by a transport.
type Invocation struct {
	// Tool is the registry name or API name.
	Tool string
	// Input is the JSON arguments object (empty means {}).
	Input json.RawMessage
	// Call is the authenticated caller.
	Call Call
	// Action is ActionMCP or ActionREST.
	Action string
	// Confirmer asks for human confirmation; nil means not available.
	Confirmer Confirmer
}

// Result is the outcome of a call. Content is the tool output on success and
// the fix sentence on error.
type Result struct {
	// Content is the tool output, or the fix sentence when IsError.
	Content any `json:"content"`
	// IsError reports a tool error.
	IsError bool `json:"is_error"`
	// Reason is the reason code of an error.
	Reason reason.Reason `json:"reason,omitempty"`
	// Fix tells the caller what to do about an error.
	Fix string `json:"fix,omitempty"`
	// RetryAfter is the seconds to wait before retrying, when known.
	RetryAfter int `json:"retry_after,omitempty"`
}

// ErrorResult converts a ToolError into an error Result.
func ErrorResult(te *ToolError) Result {
	return Result{Content: te.Fix, IsError: true, Reason: te.Reason, Fix: te.Fix, RetryAfter: te.RetryAfter}
}

// AuditRecorder is the part of the AuditService client the Invoker uses.
type AuditRecorder interface {
	// RecordEvent appends one audit event for the forwarded principal.
	RecordEvent(ctx context.Context, req *connect.Request[corev1.RecordEventRequest]) (*connect.Response[corev1.RecordEventResponse], error)
}

// InvokerOptions configures an Invoker. Zero values use defaults.
type InvokerOptions struct {
	// Logger receives one line per call (never arguments or output).
	Logger *slog.Logger
	// Clock measures durations.
	Clock clock.Clock
	// CallTimeout bounds a handler (default 20 s).
	CallTimeout time.Duration
	// AuditTimeout bounds one audit RPC (default 5 s).
	AuditTimeout time.Duration
	// MeterProvider records concord_tools_* metrics (default no-op).
	MeterProvider metric.MeterProvider
}

// Invoker runs tool calls with the safety pipeline shared by every transport.
type Invoker struct {
	reg          *Registry
	audit        AuditRecorder
	log          *slog.Logger
	clock        clock.Clock
	callTimeout  time.Duration
	auditTimeout time.Duration
	calls        metric.Int64Counter
	duration     metric.Float64Histogram
}

// NewInvoker returns an Invoker over reg that audits through audit.
func NewInvoker(reg *Registry, audit AuditRecorder, opts InvokerOptions) *Invoker {
	inv := &Invoker{
		reg: reg, audit: audit, log: opts.Logger, clock: opts.Clock,
		callTimeout: opts.CallTimeout, auditTimeout: opts.AuditTimeout,
	}
	if inv.log == nil {
		inv.log = slog.New(slog.DiscardHandler)
	}
	if inv.clock == nil {
		inv.clock = clock.Real{}
	}
	if inv.callTimeout <= 0 {
		inv.callTimeout = 20 * time.Second
	}
	if inv.auditTimeout <= 0 {
		inv.auditTimeout = 5 * time.Second
	}
	mp := opts.MeterProvider
	if mp == nil {
		mp = noop.NewMeterProvider()
	}
	m := mp.Meter("github.com/meghrazchi/concord/internal/tools")
	var err error
	if inv.calls, err = m.Int64Counter("concord_tools_calls_total",
		metric.WithDescription("Tool calls by tool, transport and result reason.")); err != nil {
		inv.calls = noop.Int64Counter{}
	}
	if inv.duration, err = m.Float64Histogram("concord_tools_call_duration_seconds",
		metric.WithDescription("Tool call duration."), metric.WithUnit("s")); err != nil {
		inv.duration = noop.Float64Histogram{}
	}
	return inv
}

// Registry returns the invoker's registry.
func (inv *Invoker) Registry() *Registry { return inv.reg }

// Invoke runs one call: lookup, scope check (default deny), size and schema
// validation, the tool's own argument checks, confirmation, the pre-send audit record for send tools (the
// call is refused when it cannot be written), the handler under a deadline,
// error mapping and the audit record of the result (failures logged).
func (inv *Invoker) Invoke(ctx context.Context, in Invocation) Result {
	start := inv.clock.Now()
	if len(bytes.TrimSpace(in.Input)) == 0 {
		in.Input = json.RawMessage("{}")
	}
	argsHash := ArgsSHA256(in.Input)
	tool, found := inv.reg.Lookup(in.Tool)
	name := tool.Name
	if !found {
		name = truncate(in.Tool, 64)
	}

	res := inv.run(ctx, in, tool, found, argsHash)

	reasonCode := ReasonOK
	if res.IsError {
		reasonCode = res.Reason
	}
	elapsed := inv.clock.Now().Sub(start)
	inv.record(ctx, in, name, in.Action, argsHash, reasonCode, elapsed)
	attrs := metric.WithAttributes(
		attribute.String("tool", metricToolName(name, found)),
		attribute.String("transport", in.Action),
		attribute.String("reason", string(reasonCode)),
	)
	inv.calls.Add(ctx, 1, attrs)
	inv.duration.Record(ctx, elapsed.Seconds(), attrs)
	inv.log.InfoContext(ctx, "tool call",
		"tool", logging.Line(name), "action", in.Action, "reason", string(reasonCode),
		"duration_ms", elapsed.Milliseconds(), "request_id", logging.Line(in.Call.RequestID),
		"org_id", in.Call.Principal.OrgID, "credential_id", in.Call.Principal.CredentialID,
		"grant_id", in.Call.Principal.GrantID)
	return res
}

func metricToolName(name string, found bool) string {
	if !found {
		return "unknown"
	}
	return name
}

func (inv *Invoker) run(ctx context.Context, in Invocation, tool Tool, found bool, argsHash string) Result {
	if !found {
		return ErrorResult(NewToolError(ReasonNotFound,
			"No tool with this name exists. List the available tools and call one of them."))
	}
	if !in.Call.Principal.HasScope(tool.Scope) {
		return ErrorResult(NewToolError(ReasonUnauthorized,
			"This key lacks the scope "+tool.Scope+" that "+tool.Name+" requires; use a key with that scope."))
	}
	if len(in.Input) > MaxInputBytes {
		return ErrorResult(NewToolError(ReasonInvalidArgument, "The tool input is larger than 1 MiB; shorten it."))
	}
	if err := tool.validateInput(in.Input); err != nil {
		return ErrorResult(AsToolError(err))
	}
	if tool.Validate != nil {
		if err := tool.Validate(in.Input); err != nil {
			return ErrorResult(AsToolError(err))
		}
	}
	if tool.Confirmation != nil {
		if msg := tool.Confirmation(in.Input); msg != "" {
			if te := confirm(ctx, in, msg, tool.ElicitationOnly); te != nil {
				return ErrorResult(te)
			}
		}
	}
	if tool.Risk == RiskSend {
		if err := inv.recordStrict(ctx, in, tool.Name, argsHash); err != nil {
			inv.log.ErrorContext(ctx, "pre-send audit failed, call refused",
				"tool", tool.Name, "request_id", logging.Line(in.Call.RequestID), "error", err)
			return ErrorResult(NewToolError(ReasonUnavailable,
				"The audit log is unavailable, so nothing was sent; retry with the same idempotency_key later."))
		}
	}
	hctx, cancel := context.WithTimeout(ctx, inv.callTimeout)
	defer cancel()
	out, err := tool.Handler(hctx, in.Call, in.Input)
	if err != nil {
		return ErrorResult(AsToolError(err))
	}
	return Result{Content: out}
}

// confirm enforces the confirmation rule: a client that supports elicitation
// must get the human's acceptance; otherwise the arguments must carry
// "confirm": true, unless the tool is ElicitationOnly, which is refused.
func confirm(ctx context.Context, in Invocation, msg string, elicitationOnly bool) *ToolError {
	if in.Confirmer != nil {
		switch in.Confirmer.Confirm(ctx, msg) {
		case ConfirmAccepted:
			return nil
		case ConfirmDeclined:
			return NewToolError(ReasonInvalidArgument,
				"The user declined the confirmation, so nothing was sent. Do not retry unless the user asks.")
		case ConfirmFailed:
			return NewToolError(ReasonUnavailable,
				"The confirmation prompt could not be shown, so nothing was sent; retry later.")
		case ConfirmUnsupported:
		default:
			return NewToolError(ReasonInternal, "")
		}
	}
	if elicitationOnly {
		return NewToolError(ReasonInvalidArgument,
			"CONFIRMATION_UNSUPPORTED: this change needs the user to confirm it in the client, and this client cannot ask, so nothing was changed. Use a client that supports MCP elicitation.")
	}
	var args struct {
		Confirm bool `json:"confirm"`
	}
	if err := json.Unmarshal(in.Input, &args); err == nil && args.Confirm {
		return nil
	}
	return NewToolError(ReasonInvalidArgument,
		"CONFIRMATION_REQUIRED: "+msg+" Ask the user to confirm, then call again with \"confirm\": true.")
}

// recordStrict writes the pre-send audit event and returns its error.
func (inv *Invoker) recordStrict(ctx context.Context, in Invocation, tool, argsHash string) error {
	return inv.sendAudit(ctx, in, tool, in.Action, argsHash, ReasonPending, 0)
}

// record writes the result audit event; failures are logged, not returned.
func (inv *Invoker) record(ctx context.Context, in Invocation, tool, action, argsHash string, r reason.Reason, d time.Duration) {
	if err := inv.sendAudit(ctx, in, tool, action, argsHash, r, d); err != nil {
		inv.log.WarnContext(ctx, "audit record failed",
			"tool", logging.Line(tool), "request_id", logging.Line(in.Call.RequestID), "error", err)
	}
}

func (inv *Invoker) sendAudit(ctx context.Context, in Invocation, tool, action, argsHash string, r reason.Reason, d time.Duration) error {
	// The record must be written even when the caller went away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inv.auditTimeout)
	defer cancel()
	req := connect.NewRequest(&corev1.RecordEventRequest{
		Action:         action,
		ToolName:       tool,
		ArgsSha256:     argsHash,
		ResultReason:   string(r),
		Duration:       durationpb.New(d),
		RequestId:      in.Call.RequestID,
		IdempotencyKey: "aud-" + randomHex(16),
	})
	setCallHeaders(req.Header(), in.Call)
	if _, err := inv.audit.RecordEvent(ctx, req); err != nil {
		return fmt.Errorf("tools: recording audit event: %w", err)
	}
	return nil
}
