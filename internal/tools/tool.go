package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Risk is the risk class of a tool (ADR-014 §3).
type Risk string

// Risk classes.
const (
	// RiskRead tools only read state and run freely within their scope.
	RiskRead Risk = "read"
	// RiskWrite tools change state but never send mail; they are idempotent.
	RiskWrite Risk = "write"
	// RiskSend tools send mail. They are budgeted per token by the Mail Core,
	// need confirmation above ConfirmRecipientThreshold recipients, and are
	// refused when the pre-send audit record cannot be written.
	RiskSend Risk = "send"
)

// Valid reports whether r is a known risk class.
func (r Risk) Valid() bool { return r == RiskRead || r == RiskWrite || r == RiskSend }

// Planned lists the documented catalog tools that are not registered yet
// because the Mail Core does not expose the RPCs behind them
// (docs/MCP_AND_TOOLS.md §3).
var Planned = []string{
	"emails.get_thread", "emails.create_draft",
}

// Call carries the authenticated caller of one tool call into the handler.
type Call struct {
	// Bearer is the caller's full key, forwarded to the Mail Core on every
	// RPC. It must never be logged or returned.
	Bearer string
	// Principal is the caller resolved by CredentialService.Authenticate.
	Principal Principal
	// RequestID correlates the call across services (X-Request-Id).
	RequestID string
	// Audience is the protected resource the transport serves (the MCP
	// server's canonical URI), sent to the Mail Core in
	// authn.ResourceHeader so an OAuth access token is accepted only for
	// the resource it was issued for. Empty for transports that are not
	// OAuth protected resources.
	Audience string
}

// Handler runs one tool call. input has already been validated against the
// tool's input schema. The returned value is marshaled as the tool output and
// must match the output schema. Errors are *ToolError or Mail Core (Connect)
// errors; anything else is reported as INTERNAL.
type Handler func(ctx context.Context, call Call, input json.RawMessage) (any, error)

// Tool is one tool definition.
type Tool struct {
	// Name is "<area>.<verb_noun>", for example "send.transactional".
	Name string
	// Title is a short human-readable name.
	Title string
	// Description says what the tool does, when to use it and its limits.
	Description string
	// Scope is the credential scope required to see and call the tool.
	Scope string
	// Risk is the risk class.
	Risk Risk
	// InputSchema is the JSON Schema (draft 2020-12) of the arguments: an
	// object with additionalProperties false and bounds on every value.
	InputSchema json.RawMessage
	// OutputSchema is the JSON Schema of a successful result.
	OutputSchema json.RawMessage
	// Handler executes the tool.
	Handler Handler
	// Validate, when set, checks rules the input schema cannot express (the
	// export formats allow no top-level anyOf or cross-field limits). It
	// runs after schema validation and before confirmation, audit and the
	// handler; errors are *ToolError.
	Validate func(input json.RawMessage) error
	// Confirmation, when set, returns a non-empty message when the call
	// needs explicit confirmation by a human before it runs (send tools
	// with many recipients). input is valid against InputSchema.
	Confirmation func(input json.RawMessage) string
	// ElicitationOnly makes the confirmation mandatory through the client's
	// own prompt (MCP elicitation): a client that cannot ask the human has
	// the call refused, and the "confirm": true argument is never accepted.
	// Staff write tools set it (ADR-026 addendum, staff tools over MCP).
	ElicitationOnly bool

	input *jsonschema.Resolved
}

// APIName is the tool name in the anthropic and openai export formats, whose
// tool names may not contain dots: "send.transactional" becomes
// "send_transactional". Invoke accepts both spellings.
func (t Tool) APIName() string { return APIName(t.Name) }

// APIName converts a registry name to its export-format spelling.
func APIName(name string) string { return strings.ReplaceAll(name, ".", "_") }

// validateInput checks input against the resolved input schema.
func (t Tool) validateInput(input json.RawMessage) error {
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(input))
	if err := dec.Decode(&decoded); err != nil {
		return NewToolError(ReasonInvalidArgument, "The tool input must be a JSON object.")
	}
	if dec.More() {
		return NewToolError(ReasonInvalidArgument, "The tool input must be a single JSON object.")
	}
	if _, ok := decoded.(map[string]any); !ok {
		return NewToolError(ReasonInvalidArgument, "The tool input must be a JSON object.")
	}
	if err := t.input.Validate(decoded); err != nil {
		return NewToolError(ReasonInvalidArgument,
			"The tool input does not match the input schema: "+truncate(err.Error(), maxSchemaErrorLen)+".")
	}
	return nil
}

const maxSchemaErrorLen = 300

var nameRE = regexp.MustCompile(`^[a-z]+\.[a-z]+(_[a-z]+)*$`)

// Registry is an immutable set of tools. It is safe for concurrent use.
type Registry struct {
	tools  []Tool
	byName map[string]int
}

// NewRegistry validates the tools and returns a registry. It fails when a
// name is malformed or duplicated (in either spelling), a scope, risk or
// handler is missing, or a schema is not a bounded draft 2020-12 object
// schema with additionalProperties false.
func NewRegistry(tools ...Tool) (*Registry, error) {
	registry := &Registry{byName: make(map[string]int, 2*len(tools))}
	for i := range tools {
		tool := tools[i]
		if err := prepare(&tool); err != nil {
			return nil, err
		}
		for _, n := range []string{tool.Name, tool.APIName()} {
			if _, dup := registry.byName[n]; dup {
				return nil, fmt.Errorf("tools: duplicate tool name %q", n)
			}
		}
		registry.tools = append(registry.tools, tool)
		registry.byName[tool.Name] = len(registry.tools) - 1
		registry.byName[tool.APIName()] = len(registry.tools) - 1
	}
	slices.SortFunc(registry.tools, func(a, b Tool) int { return strings.Compare(a.Name, b.Name) })
	for i := range registry.tools {
		registry.byName[registry.tools[i].Name], registry.byName[registry.tools[i].APIName()] = i, i
	}
	return registry, nil
}

func prepare(tool *Tool) error {
	switch {
	case !nameRE.MatchString(tool.Name) || len(tool.Name) > 64:
		return fmt.Errorf("tools: invalid tool name %q", tool.Name)
	case strings.TrimSpace(tool.Title) == "" || strings.TrimSpace(tool.Description) == "":
		return fmt.Errorf("tools: %s: title and description are required", tool.Name)
	case tool.Scope == "":
		return fmt.Errorf("tools: %s: scope is required", tool.Name)
	case !tool.Risk.Valid():
		return fmt.Errorf("tools: %s: invalid risk %q", tool.Name, tool.Risk)
	case tool.Handler == nil:
		return fmt.Errorf("tools: %s: handler is required", tool.Name)
	}
	in, err := compileSchema(tool.InputSchema, true)
	if err != nil {
		return fmt.Errorf("tools: %s: input schema: %w", tool.Name, err)
	}
	if _, err := compileSchema(tool.OutputSchema, false); err != nil {
		return fmt.Errorf("tools: %s: output schema: %w", tool.Name, err)
	}
	tool.input = in
	return nil
}

// ErrSchema is returned for a schema that breaks the registry rules.
var ErrSchema = errors.New("schema rule violated")

func compileSchema(raw json.RawMessage, input bool) (*jsonschema.Resolved, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: missing", ErrSchema)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("decoding: %w", err)
	}
	if schema.Schema != "https://json-schema.org/draft/2020-12/schema" {
		return nil, fmt.Errorf("%w: $schema must be draft 2020-12", ErrSchema)
	}
	if schema.Type != "object" {
		return nil, fmt.Errorf("%w: type must be object", ErrSchema)
	}
	if input && (schema.AdditionalProperties == nil || schema.AdditionalProperties.Not == nil) {
		return nil, fmt.Errorf("%w: additionalProperties must be false", ErrSchema)
	}
	if input {
		if err := checkBounds(&schema, "#"); err != nil {
			return nil, err
		}
	}
	res, err := schema.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("resolving: %w", err)
	}
	return res, nil
}

// checkBounds requires a description on every property and a bound on every
// string, number, array and object below the root.
func checkBounds(schema *jsonschema.Schema, path string) error {
	switch schema.Type {
	case "number", "integer":
		lower := schema.Minimum != nil || schema.ExclusiveMinimum != nil
		upper := schema.Maximum != nil || schema.ExclusiveMaximum != nil
		if (!lower || !upper) && len(schema.Enum) == 0 {
			return fmt.Errorf("%w: %s: number without minimum and maximum", ErrSchema, path)
		}
	case "string":
		if schema.MaxLength == nil && len(schema.Enum) == 0 {
			return fmt.Errorf("%w: %s: string without maxLength", ErrSchema, path)
		}
	case "array":
		if schema.MaxItems == nil || schema.Items == nil {
			return fmt.Errorf("%w: %s: array without maxItems or items", ErrSchema, path)
		}
		return checkBounds(schema.Items, path+"/items")
	case "object":
		return checkObjectBounds(schema, path)
	}
	return nil
}

func checkObjectBounds(s *jsonschema.Schema, path string) error {
	open := s.AdditionalProperties != nil && s.AdditionalProperties.Not == nil
	if open {
		if path != "#" && s.MaxProperties == nil {
			return fmt.Errorf("%w: %s: open object without maxProperties", ErrSchema, path)
		}
		if err := checkBounds(s.AdditionalProperties, path+"/additionalProperties"); err != nil {
			return err
		}
	}
	for name, p := range s.Properties {
		if strings.TrimSpace(p.Description) == "" {
			return fmt.Errorf("%w: %s/%s: property without description", ErrSchema, path, name)
		}
		if err := checkBounds(p, path+"/"+name); err != nil {
			return err
		}
	}
	return nil
}

// Tools returns every tool, sorted by name.
func (r *Registry) Tools() []Tool { return slices.Clone(r.tools) }

// Lookup returns the tool with the registry name or its API name.
func (r *Registry) Lookup(name string) (Tool, bool) {
	i, ok := r.byName[name]
	if !ok {
		return Tool{}, false
	}
	return r.tools[i], true
}

// Visible returns the tools whose scope p holds, sorted by name. Tools outside
// the principal's scopes are hidden (default deny).
func (r *Registry) Visible(p Principal) []Tool {
	out := make([]Tool, 0, len(r.tools))
	for i := range r.tools {
		if p.HasScope(r.tools[i].Scope) {
			out = append(out, r.tools[i])
		}
	}
	return out
}

// Scopes returns the distinct scopes the registry's tools require, sorted.
func (r *Registry) Scopes() []string {
	var out []string
	for i := range r.tools {
		if !slices.Contains(out, r.tools[i].Scope) {
			out = append(out, r.tools[i].Scope)
		}
	}
	slices.Sort(out)
	return out
}

// truncate caps s at n bytes on a rune boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !isRuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
