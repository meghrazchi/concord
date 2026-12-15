package template

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/net/html"

	"github.com/meghrazchi/concord/internal/core/message"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Source is the author's text of one template version.
type Source struct {
	// Subject is the Liquid subject line.
	Subject string
	// MJML is an MJML document; exactly one of MJML and HTML is set.
	MJML string
	// HTML is an HTML document written by hand.
	HTML string
	// Text is the Liquid plain-text part; empty means "generate it from
	// the HTML".
	Text string
}

// Compiled is a Source after compilation: what a version stores.
type Compiled struct {
	// Subject is the Liquid subject, as written.
	Subject string
	// MJML is the MJML source, empty for an HTML template.
	MJML string
	// HTML is the HTML with its Liquid markup left in.
	HTML string
	// Text is the Liquid plain-text part, written or generated.
	Text string
	// RequiredVars are the variables a send must supply, sorted.
	RequiredVars []string
}

// Content is the Liquid text of the three parts of a message, ready to be
// rendered.
type Content struct {
	// Subject is the Liquid subject line.
	Subject string
	// HTML is the Liquid HTML part.
	HTML string
	// Text is the Liquid plain-text part.
	Text string
}

// Rendered is a message's parts after Liquid ran.
type Rendered struct {
	// Subject is the subject line, on one line.
	Subject string
	// HTML is the HTML part.
	HTML string
	// Text is the plain-text part.
	Text string
}

// Compiler turns template sources into versions and renders versions into
// messages. It is safe for concurrent use.
type Compiler struct {
	mjml    ports.MJMLCompiler
	sandbox *Sandbox
}

// NewCompiler returns a Compiler. mjml may be nil, which makes MJML sources
// fail with model.ErrUnavailable (a platform without the MJML engine still
// serves HTML templates). A nil sandbox gets the default limits.
func NewCompiler(mjml ports.MJMLCompiler, sandbox *Sandbox) *Compiler {
	if sandbox == nil {
		sandbox = NewSandbox(Limits{})
	}
	return &Compiler{mjml: mjml, sandbox: sandbox}
}

// Limits returns the sandbox limits in force.
func (c *Compiler) Limits() Limits { return c.sandbox.Limits() }

// Compile validates a source and returns the version content: MJML turned
// into HTML, Liquid checked in every part, the plain text generated when
// absent, and the required variables derived. Errors: ErrSyntax and
// ErrLimit for the author's mistakes, model.ErrUnavailable when the MJML
// engine fails.
func (c *Compiler) Compile(ctx context.Context, source Source) (Compiled, error) {
	hasMJML, hasHTML := strings.TrimSpace(source.MJML) != "", strings.TrimSpace(source.HTML) != ""
	switch {
	case hasMJML == hasHTML:
		return Compiled{}, fail(ErrSyntax, "give either mjml or html, exactly one of them")
	case strings.TrimSpace(source.Subject) == "":
		return Compiled{}, fail(ErrSyntax, "the subject is required")
	case len(source.Subject) > message.MaxSubjectOctets:
		return Compiled{}, fail(ErrLimit, fmt.Sprintf("the subject may be at most %d bytes", message.MaxSubjectOctets))
	}
	markup := source.HTML
	if hasMJML {
		markup = source.MJML
	}
	found := newAnalysis()
	for _, text := range []string{source.Subject, markup, source.Text} {
		partial, err := analyze(text, c.sandbox.Limits())
		if err != nil {
			return Compiled{}, err
		}
		found.merge(partial)
	}
	compiled := Compiled{Subject: source.Subject, HTML: source.HTML, Text: source.Text, RequiredVars: found.required()}
	if hasMJML {
		var err error
		if compiled.HTML, err = c.compileMJML(ctx, source.MJML); err != nil {
			return Compiled{}, err
		}
		compiled.MJML = source.MJML
	}
	if len(compiled.HTML) > c.sandbox.Limits().MaxOutputBytes {
		return Compiled{}, fail(ErrLimit, fmt.Sprintf("the HTML may be at most %d bytes", c.sandbox.Limits().MaxOutputBytes))
	}
	if strings.TrimSpace(compiled.Text) == "" {
		compiled.Text = message.HTMLToText(compiled.HTML)
	}
	for _, text := range []string{compiled.Subject, compiled.HTML, compiled.Text} {
		if err := c.sandbox.Check(text); err != nil {
			return Compiled{}, err
		}
	}
	return compiled, nil
}

// compileMJML runs the MJML engine and maps its errors.
func (c *Compiler) compileMJML(ctx context.Context, source string) (string, error) {
	if c.mjml == nil {
		return "", fmt.Errorf("template: the MJML engine is not configured: %w", model.ErrUnavailable)
	}
	out, err := c.mjml.Compile(ctx, source)
	switch {
	case err == nil:
		return out, nil
	case errors.Is(err, model.ErrInvalid):
		var invalid *model.ValidationError
		if errors.As(err, &invalid) {
			return "", fail(ErrSyntax, "invalid MJML: "+invalid.Reason)
		}
		return "", fail(ErrSyntax, "invalid MJML")
	default:
		return "", fmt.Errorf("template: compiling MJML: %w", err)
	}
}

// Render renders content with variables. Missing variables render empty;
// use Missing to refuse them first.
func (c *Compiler) Render(ctx context.Context, content Content, variables map[string]any) (Rendered, error) {
	if err := ValidateVariables(variables, c.sandbox.Limits()); err != nil {
		return Rendered{}, fail(ErrVariables, Message(err))
	}
	subject, err := c.sandbox.Render(ctx, content.Subject, variables, ModeText)
	if err != nil {
		return Rendered{}, inPart("subject", err)
	}
	body, err := c.sandbox.Render(ctx, content.HTML, variables, ModeHTML)
	if err != nil {
		return Rendered{}, inPart("html", err)
	}
	text, err := c.sandbox.Render(ctx, content.Text, variables, ModeText)
	if err != nil {
		return Rendered{}, inPart("text", err)
	}
	if err := checkLinks(body); err != nil {
		return Rendered{}, err
	}
	return Rendered{Subject: strings.Join(strings.Fields(subject), " "), HTML: body, Text: text}, nil
}

// Missing returns the required variables that variables does not have, in
// order. A variable set to null is present.
func Missing(required []string, variables map[string]any) []string {
	var missing []string
	for _, name := range required {
		if _, present := variables[name]; !present {
			missing = append(missing, name)
		}
	}
	return missing
}

// Placeholders returns variables plus a "[name]" placeholder for each
// missing required variable, so a preview shows where a value goes.
func Placeholders(required []string, variables map[string]any) map[string]any {
	filled := make(map[string]any, len(variables)+len(required))
	for name, value := range variables {
		filled[name] = value
	}
	for _, name := range Missing(required, variables) {
		filled[name] = "[" + name + "]"
	}
	return filled
}

// unsafeSchemes run code or smuggle content when a client follows them.
var unsafeSchemes = []string{"javascript:", "vbscript:", "data:"}

// linkAttributes carry URLs.
var linkAttributes = []string{"href", "src", "action", "formaction", "background", "poster", "xlink:href"}

// checkLinks refuses rendered HTML that links to a scheme that runs code:
// a variable written into href="{{ url }}" is the sender's data, not the
// author's, and must not turn a message into a script vector. Inline
// images (data:image/...) are left to the content rules.
func checkLinks(rendered string) error {
	tokenizer := html.NewTokenizer(strings.NewReader(rendered))
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			return nil
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttributes := tokenizer.TagName()
			if string(name) == "script" {
				return fail(ErrUnsafeContent, "the rendered HTML contains a script element")
			}
			for hasAttributes {
				var key, value []byte
				key, value, hasAttributes = tokenizer.TagAttr()
				if slices.Contains(linkAttributes, strings.ToLower(string(key))) && unsafeLink(string(value)) {
					return fail(ErrUnsafeContent, fmt.Sprintf("the rendered HTML has a %s link that uses a scheme that runs code", key))
				}
			}
		default:
		}
	}
}

// unsafeLink reports whether a URL starts with an unsafe scheme once the
// whitespace and control characters browsers ignore are removed.
func unsafeLink(value string) bool {
	cleaned := strings.Map(func(r rune) rune {
		if r <= ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToLower(value))
	for _, scheme := range unsafeSchemes {
		if strings.HasPrefix(cleaned, scheme) {
			return !strings.HasPrefix(cleaned, "data:image/")
		}
	}
	return false
}
