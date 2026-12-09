package tools

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Format is a tool-definition export format for GET /v1/tools.
type Format string

// Export formats.
const (
	// FormatAnthropic is the Anthropic Messages API "tools" array:
	// [{name, description, input_schema}].
	FormatAnthropic Format = "anthropic"
	// FormatOpenAI is the OpenAI-compatible function list:
	// [{type: "function", function: {name, description, parameters}}].
	FormatOpenAI Format = "openai"
	// FormatJSONSchema is the raw registry view with both schemas, scope and
	// risk: [{name, api_name, title, description, scope, risk, input_schema,
	// output_schema}].
	FormatJSONSchema Format = "jsonschema"
)

// ErrUnknownFormat is returned by ParseFormat for an unsupported value.
var ErrUnknownFormat = errors.New("tools: unknown format (use anthropic, openai or jsonschema)")

// ParseFormat parses a format name; empty means FormatAnthropic.
func ParseFormat(s string) (Format, error) {
	switch f := Format(s); f {
	case "":
		return FormatAnthropic, nil
	case FormatAnthropic, FormatOpenAI, FormatJSONSchema:
		return f, nil
	default:
		return "", ErrUnknownFormat
	}
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type openAIFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type openAITool struct {
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type schemaTool struct {
	Name         string          `json:"name"`
	APIName      string          `json:"api_name"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	Scope        string          `json:"scope"`
	Risk         Risk            `json:"risk"`
	InputSchema  json.RawMessage `json:"input_schema"`
	OutputSchema json.RawMessage `json:"output_schema"`
}

// Export renders tools in format as an indented JSON array. The anthropic and
// openai formats use API names (dots replaced by underscores) because those
// APIs do not allow dots in tool names.
func Export(format Format, tools []Tool) ([]byte, error) {
	var decoded any
	switch format {
	case FormatAnthropic:
		out := make([]anthropicTool, 0, len(tools))
		for i := range tools {
			t := &tools[i]
			out = append(out, anthropicTool{Name: t.APIName(), Description: t.Description, InputSchema: t.InputSchema})
		}
		decoded = out
	case FormatOpenAI:
		out := make([]openAITool, 0, len(tools))
		for i := range tools {
			t := &tools[i]
			out = append(out, openAITool{Type: "function", Function: openAIFunction{
				Name: t.APIName(), Description: t.Description, Parameters: t.InputSchema,
			}})
		}
		decoded = out
	case FormatJSONSchema:
		out := make([]schemaTool, 0, len(tools))
		for i := range tools {
			t := &tools[i]
			out = append(out, schemaTool{
				Name: t.Name, APIName: t.APIName(), Title: t.Title, Description: t.Description,
				Scope: t.Scope, Risk: t.Risk, InputSchema: t.InputSchema, OutputSchema: t.OutputSchema,
			})
		}
		decoded = out
	default:
		return nil, ErrUnknownFormat
	}
	b, err := json.MarshalIndent(decoded, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("tools: export: %w", err)
	}
	return append(b, '\n'), nil
}
