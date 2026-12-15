package concord

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Template is an email template: a stable slug, a stream and the number of
// its published version. Send it with SendRequest.TemplateSlug.
type Template struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
	// Stream is "transactional" or "marketing"; fixed at creation.
	Stream string `json:"stream"`
	// ActiveVersion is the published version number; 0 when none is.
	ActiveVersion int        `json:"active_version"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
}

// TemplateVersion is one immutable version of a template. Version lists
// leave MJML, HTML and Text empty.
type TemplateVersion struct {
	ID      string `json:"id"`
	Number  int    `json:"number"`
	Subject string `json:"subject"`
	MJML    string `json:"mjml,omitempty"`
	// HTML keeps the Liquid markup; MJML is already compiled into it.
	HTML string `json:"html,omitempty"`
	Text string `json:"text,omitempty"`
	// RequiredVariables are the variables a send must supply.
	RequiredVariables []string   `json:"required_variables"`
	CreatedAt         *time.Time `json:"created_at,omitempty"`
}

// UpsertTemplateRequest is the body of POST /v1/templates: the source of a
// new version.
type UpsertTemplateRequest struct {
	// Slug names the template; a new slug creates it.
	Slug string `json:"slug"`
	Name string `json:"name"`
	// Stream is "transactional" (default) or "marketing"; an existing
	// template keeps its own.
	Stream string `json:"stream,omitempty"`
	// Subject is a Liquid subject line.
	Subject string `json:"subject"`
	// MJML or HTML is the body: give exactly one.
	MJML string `json:"mjml,omitempty"`
	HTML string `json:"html,omitempty"`
	// Text is the Liquid plain-text part; generated from the HTML when empty.
	Text string `json:"text,omitempty"`
	// Publish makes the new version the published one.
	Publish bool `json:"publish,omitempty"`
}

// SavedTemplate is the result of UpsertTemplate.
type SavedTemplate struct {
	Template Template        `json:"template"`
	Version  TemplateVersion `json:"version"`
	// Lint is the content lint of the version rendered with placeholder
	// values (warnings only); nil when unavailable.
	Lint *LintResult `json:"lint"`
}

// TemplateDetail is a template with one version; Version is nil when the
// template has none.
type TemplateDetail struct {
	Template Template         `json:"template"`
	Version  *TemplateVersion `json:"version"`
}

// TemplatePreview is a template rendered with variables.
type TemplatePreview struct {
	Subject           string   `json:"subject"`
	HTML              string   `json:"html"`
	Text              string   `json:"text"`
	RequiredVariables []string `json:"required_variables"`
	// MissingVariables are the required variables that were not given; the
	// preview shows "[name]" for them.
	MissingVariables []string `json:"missing_variables"`
	// Lint is the content lint of the rendered message (warnings only);
	// nil when unavailable.
	Lint *LintResult `json:"lint"`
}

// ValidateTemplateRequest is a template source to check without storing it.
type ValidateTemplateRequest struct {
	// Stream is the stream the lint judges the content for.
	Stream  string `json:"stream,omitempty"`
	Subject string `json:"subject"`
	MJML    string `json:"mjml,omitempty"`
	HTML    string `json:"html,omitempty"`
	Text    string `json:"text,omitempty"`
	// Variables are sample values for the placeholders.
	Variables map[string]any `json:"variables,omitempty"`
}

// UpsertTemplate stores the source as the next version of a template
// (POST /v1/templates). The version is a draft until PublishTemplateVersion,
// unless req.Publish is set. A source that does not compile fails with
// ErrTemplateInvalid.
func (c *Client) UpsertTemplate(ctx context.Context, req *UpsertTemplateRequest, opts ...CallOption) (*SavedTemplate, error) {
	if req == nil || req.Slug == "" || req.Name == "" {
		return nil, errors.New("concord: template slug and name are required")
	}
	var out SavedTemplate
	if err := c.do(ctx, http.MethodPost, "/v1/templates", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTemplates returns one page of templates, newest first.
func (c *Client) ListTemplates(ctx context.Context, o *ListOptions) (*Page[Template], error) {
	return getPage[Template](ctx, c, "/v1/templates", o.values())
}

// Templates iterates over all templates.
func (c *Client) Templates(ctx context.Context, o *ListOptions) iter.Seq2[Template, error] {
	var base ListOptions
	if o != nil {
		base = *o
	}
	return paginate(&base, func(lo *ListOptions) (*Page[Template], error) { return c.ListTemplates(ctx, lo) })
}

// GetTemplate returns a template with one version (GET /v1/templates/{id}).
// Version 0 means the published version, or the newest when nothing is
// published.
func (c *Client) GetTemplate(ctx context.Context, id string, version int) (*TemplateDetail, error) {
	if err := requireID("template id", id); err != nil {
		return nil, err
	}
	q := url.Values{}
	if version > 0 {
		q.Set("version", strconv.Itoa(version))
	}
	var out TemplateDetail
	if err := c.do(ctx, http.MethodGet, "/v1/templates/"+esc(id), q, nil, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTemplateVersions returns one page of a template's versions, newest
// first and without bodies.
func (c *Client) ListTemplateVersions(ctx context.Context, id string, o *ListOptions) (*Page[TemplateVersion], error) {
	if err := requireID("template id", id); err != nil {
		return nil, err
	}
	return getPage[TemplateVersion](ctx, c, "/v1/templates/"+esc(id)+"/versions", o.values())
}

// PreviewTemplate renders a stored version with variables (POST
// /v1/templates/{id}/preview). Version 0 means the published version.
func (c *Client) PreviewTemplate(ctx context.Context, id string, version int, variables map[string]any) (*TemplatePreview, error) {
	if err := requireID("template id", id); err != nil {
		return nil, err
	}
	body := struct {
		Version   int            `json:"version,omitempty"`
		Variables map[string]any `json:"variables,omitempty"`
	}{version, variables}
	var out TemplatePreview
	if err := c.do(ctx, http.MethodPost, "/v1/templates/"+esc(id)+"/preview", nil, body, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// ValidateTemplate compiles a source, renders it with sample variables and
// lints it, storing nothing (POST /v1/templates/validate).
func (c *Client) ValidateTemplate(ctx context.Context, req *ValidateTemplateRequest) (*TemplatePreview, error) {
	if req == nil {
		return nil, errors.New("concord: nil validate request")
	}
	var out TemplatePreview
	if err := c.do(ctx, http.MethodPost, "/v1/templates/validate", nil, req, &out, nil); err != nil {
		return nil, err
	}
	return &out, nil
}

// PublishTemplateVersion makes a version the one sends use (POST
// /v1/templates/{id}/versions/{version}/publish).
func (c *Client) PublishTemplateVersion(ctx context.Context, id string, version int, opts ...CallOption) (*Template, error) {
	if err := requireID("template id", id); err != nil {
		return nil, err
	}
	if version < 1 {
		return nil, errors.New("concord: template version must be 1 or more")
	}
	var out struct {
		Template Template `json:"template"`
	}
	path := "/v1/templates/" + esc(id) + "/versions/" + strconv.Itoa(version) + "/publish"
	if err := c.do(ctx, http.MethodPost, path, nil, nil, &out, opts); err != nil {
		return nil, err
	}
	return &out.Template, nil
}

// DeleteTemplate deletes a template and all its versions (DELETE
// /v1/templates/{id}).
func (c *Client) DeleteTemplate(ctx context.Context, id string) error {
	if err := requireID("template id", id); err != nil {
		return err
	}
	return c.do(ctx, http.MethodDelete, "/v1/templates/"+esc(id), nil, nil, nil, nil)
}
