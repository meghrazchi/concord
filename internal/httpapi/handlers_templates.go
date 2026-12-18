package httpapi

import (
	"net/http"
	"strconv"

	"google.golang.org/protobuf/types/known/structpb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const (
	maxTemplateName  = 200
	maxTemplateSlug  = 64
	maxTemplateBytes = 256 << 10
)

type templateJSON struct {
	ID            string  `json:"id"`
	Slug          string  `json:"slug"`
	Name          string  `json:"name"`
	Stream        string  `json:"stream"`
	ActiveVersion int32   `json:"active_version"`
	CreatedAt     *string `json:"created_at"`
}

func toTemplate(t *corev1.Template) templateJSON {
	return templateJSON{
		ID: t.GetId(), Slug: t.GetSlug(), Name: t.GetName(), Stream: streamName(t.GetStream()),
		ActiveVersion: t.GetActiveVersion(), CreatedAt: rfc3339(t.GetCreatedAt()),
	}
}

type templateVersionJSON struct {
	ID                string   `json:"id"`
	Number            int32    `json:"number"`
	Subject           string   `json:"subject"`
	MJML              string   `json:"mjml,omitempty"`
	HTML              string   `json:"html,omitempty"`
	Text              string   `json:"text,omitempty"`
	RequiredVariables []string `json:"required_variables"`
	CreatedAt         *string  `json:"created_at"`
}

func toTemplateVersion(v *corev1.TemplateVersion) templateVersionJSON {
	required := v.GetRequiredVariables()
	if required == nil {
		required = []string{}
	}
	return templateVersionJSON{
		ID: v.GetId(), Number: v.GetNumber(), Subject: v.GetSubject(), MJML: v.GetMjml(), HTML: v.GetHtml(), Text: v.GetText(),
		RequiredVariables: required, CreatedAt: rfc3339(v.GetCreatedAt()),
	}
}

type templatePreviewJSON struct {
	Subject           string          `json:"subject"`
	HTML              string          `json:"html"`
	Text              string          `json:"text"`
	RequiredVariables []string        `json:"required_variables"`
	MissingVariables  []string        `json:"missing_variables"`
	Lint              *lintResultJSON `json:"lint"`
}

func toTemplatePreview(p *corev1.TemplatePreview) templatePreviewJSON {
	out := templatePreviewJSON{
		Subject: p.GetSubject(), HTML: p.GetHtml(), Text: p.GetText(),
		RequiredVariables: nonNilStrings(p.GetRequiredVariables()), MissingVariables: nonNilStrings(p.GetMissingVariables()),
	}
	out.Lint = optionalLint(p.GetLint())
	return out
}

func optionalLint(lint *corev1.LintMessageResponse) *lintResultJSON {
	if lint == nil {
		return nil
	}
	result := toLintResult(lint)
	return &result
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// variablesStruct converts the variables of a request body to the wire
// form; a value protobuf cannot carry is a bad request.
func variablesStruct(w http.ResponseWriter, r *http.Request, variables map[string]any) (*structpb.Struct, bool) {
	if len(variables) == 0 {
		return nil, true
	}
	out, err := structpb.NewStruct(variables)
	if err != nil {
		invalid(w, r, "variables", "variables must be a JSON object of strings, numbers, booleans, lists and objects.")
		return nil, false
	}
	return out, true
}

// templateSource is the text of a template version in a request body.
type templateSource struct {
	Subject string `json:"subject"`
	MJML    string `json:"mjml"`
	HTML    string `json:"html"`
	Text    string `json:"text"`
}

// validateTemplateSource checks the shape of a source; the core compiles it.
func validateTemplateSource(in *templateSource) (field, msg string) {
	switch {
	case in.Subject == "" || len(in.Subject) > maxSubject:
		return "subject", "subject is required, at most 998 characters."
	case (in.MJML == "") == (in.HTML == ""):
		return "mjml", "Give exactly one of mjml and html."
	case len(in.MJML) > maxTemplateBytes || len(in.HTML) > maxTemplateBytes || len(in.Text) > maxTemplateBytes:
		return "mjml", "A template part is at most 256 KiB."
	}
	return "", ""
}

type upsertTemplateRequest struct {
	templateSource
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Stream  string `json:"stream"`
	Publish bool   `json:"publish"`
}

func (a *API) upsertTemplate(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in upsertTemplateRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	stream, ok := parseStream(in.Stream)
	switch {
	case !ok:
		invalid(w, r, "stream", "stream must be transactional or marketing.")
		return
	case in.Slug == "" || len(in.Slug) > maxTemplateSlug:
		invalid(w, r, "slug", "slug is required, at most 64 characters.")
		return
	case in.Name == "" || len(in.Name) > maxTemplateName:
		invalid(w, r, "name", "name is required, at most 200 characters.")
		return
	}
	if field, msg := validateTemplateSource(&in.templateSource); field != "" {
		invalid(w, r, field, msg)
		return
	}
	res, ok := call(a, w, r, &corev1.UpsertTemplateRequest{
		Slug: in.Slug, Name: in.Name, Stream: stream, Subject: in.Subject, Mjml: in.MJML, Html: in.HTML, Text: in.Text,
		Publish: in.Publish, IdempotencyKey: key,
	}, a.templates.UpsertTemplate)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, struct {
		Template templateJSON        `json:"template"`
		Version  templateVersionJSON `json:"version"`
		Lint     *lintResultJSON     `json:"lint"`
	}{toTemplate(res.GetTemplate()), toTemplateVersion(res.GetVersion()), optionalLint(res.GetLint())})
}

func (a *API) listTemplates(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListTemplatesRequest{Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor}}, a.templates.ListTemplates)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetTemplates(), toTemplate), res.GetPage().GetNextPageToken()))
}

// versionParam reads an optional "version" query parameter (0 means the
// published version).
func versionParam(w http.ResponseWriter, r *http.Request) (int32, bool) {
	raw := r.URL.Query().Get("version")
	if raw == "" {
		return 0, true
	}
	number, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || number < 1 {
		invalid(w, r, "version", "version must be a positive integer.")
		return 0, false
	}
	return int32(number), true
}

func (a *API) getTemplate(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	version, ok := versionParam(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetTemplateRequest{TemplateId: id, Version: version}, a.templates.GetTemplate)
	if !ok {
		return
	}
	out := struct {
		Template templateJSON         `json:"template"`
		Version  *templateVersionJSON `json:"version"`
	}{Template: toTemplate(res.GetTemplate())}
	if res.GetVersion() != nil {
		v := toTemplateVersion(res.GetVersion())
		out.Version = &v
	}
	writeJSON(w, r, http.StatusOK, out)
}

func (a *API) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteTemplateRequest{TemplateId: id, IdempotencyKey: key}, a.templates.DeleteTemplate); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) listTemplateVersions(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListTemplateVersionsRequest{
		TemplateId: id, Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.templates.ListTemplateVersions)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetVersions(), toTemplateVersion), res.GetPage().GetNextPageToken()))
}

type previewTemplateRequest struct {
	Version   int32          `json:"version"`
	Variables map[string]any `json:"variables"`
}

func (a *API) previewTemplate(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in previewTemplateRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	variables, ok := variablesStruct(w, r, in.Variables)
	if !ok {
		return
	}
	if in.Version < 0 {
		invalid(w, r, "version", "version must be a positive integer.")
		return
	}
	res, ok := call(a, w, r, &corev1.PreviewTemplateRequest{TemplateId: id, Version: in.Version, Variables: variables}, a.templates.PreviewTemplate)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toTemplatePreview(res.GetPreview()))
}

type validateTemplateRequest struct {
	templateSource
	Stream    string         `json:"stream"`
	Variables map[string]any `json:"variables"`
}

func (a *API) validateTemplate(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in validateTemplateRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	stream, ok := parseStream(in.Stream)
	if !ok {
		invalid(w, r, "stream", "stream must be transactional or marketing.")
		return
	}
	if field, msg := validateTemplateSource(&in.templateSource); field != "" {
		invalid(w, r, field, msg)
		return
	}
	variables, ok := variablesStruct(w, r, in.Variables)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ValidateTemplateRequest{
		Stream: stream, Subject: in.Subject, Mjml: in.MJML, Html: in.HTML, Text: in.Text, Variables: variables,
	}, a.templates.ValidateTemplate)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toTemplatePreview(res.GetPreview()))
}

func (a *API) publishTemplateVersion(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	number, err := strconv.ParseInt(r.PathValue("version"), 10, 32)
	if err != nil || number < 1 {
		invalid(w, r, "version", "version must be a positive integer.")
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.PublishVersionRequest{
		TemplateId: id, Version: int32(number), IdempotencyKey: key,
	}, a.templates.PublishVersion)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Template templateJSON `json:"template"`
	}{toTemplate(res.GetTemplate())})
}
