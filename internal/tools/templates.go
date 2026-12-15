package tools

import (
	"context"
	"encoding/json"

	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeTemplateWrite is the scope of templates.validate.
const ScopeTemplateWrite = "template:write"

type templateValidateInput struct {
	Subject   string         `json:"subject"`
	MJML      string         `json:"mjml"`
	HTML      string         `json:"html"`
	Text      string         `json:"text"`
	Variables map[string]any `json:"variables"`
}

type templateValidateOutput struct {
	Subject           string      `json:"subject"`
	HTML              string      `json:"html"`
	Text              string      `json:"text"`
	RequiredVariables []string    `json:"required_variables"`
	MissingVariables  []string    `json:"missing_variables"`
	Lint              *lintOutput `json:"lint,omitempty"`
}

func templatesValidate(client corev1connect.TemplateServiceClient) Tool {
	return Tool{
		Name:  "templates.validate",
		Title: "Check an email template",
		Description: "Compiles an email template (MJML or HTML with Liquid placeholders such as {{ name }}), " +
			"renders it with the sample variables and lints the result with the same content rules a send gets. " +
			"Returns the rendered subject, HTML and text, the variables the template requires, the ones the " +
			"sample did not give, and the lint verdict with each finding and its fix. A template that does not " +
			"compile or breaks a sandbox limit fails with TEMPLATE_INVALID and says why. Nothing is stored or " +
			"sent; use it while writing a template and fix every finding you can. Read-only.",
		Scope:        ScopeTemplateWrite,
		Risk:         RiskRead,
		InputSchema:  mustSchema("templates.validate.input"),
		OutputSchema: mustSchema("templates.validate.output"),
		Validate:     templateValidateInputs,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in templateValidateInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			req := &corev1.ValidateTemplateRequest{
				Stream: corev1.Stream_STREAM_TRANSACTIONAL, Subject: in.Subject, Mjml: in.MJML, Html: in.HTML, Text: in.Text,
			}
			if len(in.Variables) > 0 {
				variables, err := structpb.NewStruct(in.Variables)
				if err != nil {
					return nil, NewToolError(ReasonInvalidArgument, "variables must be a JSON object of strings, numbers, booleans, lists and objects.")
				}
				req.Variables = variables
			}
			resp, err := client.ValidateTemplate(ctx, coreRequest(call, req))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			preview := resp.Msg.GetPreview()
			out := templateValidateOutput{
				Subject: preview.GetSubject(), HTML: preview.GetHtml(), Text: preview.GetText(),
				RequiredVariables: append([]string{}, preview.GetRequiredVariables()...),
				MissingVariables:  append([]string{}, preview.GetMissingVariables()...),
			}
			if lint := preview.GetLint(); lint != nil {
				report := buildLint(lint)
				out.Lint = &report
			}
			return out, nil
		},
	}
}

// templateValidateInputs requires exactly one of mjml and html (the schema
// cannot express "one of").
func templateValidateInputs(input json.RawMessage) error {
	var in templateValidateInput
	if err := decodeInput(input, &in); err != nil {
		return err
	}
	if (in.MJML == "") == (in.HTML == "") {
		return NewToolError(ReasonInvalidArgument, "Provide exactly one of mjml and html.")
	}
	return nil
}
