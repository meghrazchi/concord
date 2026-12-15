package toolstest

import (
	"context"
	"strings"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// TemplateValidations returns the ValidateTemplate requests received.
func (c *Core) TemplateValidations() []*corev1.ValidateTemplateRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*corev1.ValidateTemplateRequest(nil), c.validations...)
}

// ValidateTemplate implements TemplateService (template:write). It "renders"
// the source with the variables by replacing {{ name }}, requires the
// variable "name", refuses a source containing "{% if %}" as TEMPLATE_INVALID
// and lints every source as a pass with one finding when the HTML has a
// URL shortener.
func (c *Core) ValidateTemplate(_ context.Context, req *connect.Request[corev1.ValidateTemplateRequest]) (*connect.Response[corev1.ValidateTemplateResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "template:write"); err != nil {
		return nil, err
	}
	in := req.Msg
	c.validations = append(c.validations, in)
	source := in.GetHtml() + in.GetMjml()
	if strings.Contains(source, "{% if %}") {
		return nil, reason.Errorf(reason.TemplateInvalid, "line 1: if needs a condition")
	}
	preview := &corev1.TemplatePreview{RequiredVariables: []string{"name"}, MissingVariables: []string{}}
	value, given := in.GetVariables().AsMap()["name"].(string)
	if !given {
		value = "[name]"
		preview.MissingVariables = []string{"name"}
	}
	render := func(text string) string { return strings.ReplaceAll(text, "{{ name }}", value) }
	preview.Subject, preview.Html, preview.Text = render(in.GetSubject()), render(source), render(in.GetText())
	preview.Lint = &corev1.LintMessageResponse{Score: 0, Verdict: corev1.ContentVerdict_CONTENT_VERDICT_PASS, WarnScore: 3, RejectScore: 5}
	if strings.Contains(source, "bit.ly") {
		preview.Lint.Score = 2
		preview.Lint.Findings = []*corev1.ContentFinding{{Rule: "URL_SHORTENER", Weight: 2, Count: 1, Summary: "a link uses a URL shortener", Fix: "use the full URL"}}
	}
	return connect.NewResponse(&corev1.ValidateTemplateResponse{Preview: preview}), nil
}
