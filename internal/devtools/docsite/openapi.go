package docsite

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// httpMethods are the operation keys of an OpenAPI path item, in the order
// operations of one path are listed.
var httpMethods = []string{"get", "put", "post", "patch", "delete", "options", "head", "trace"}

const (
	restDir        = "rest/"
	restSchemaPage = restDir + "schemas.html"
	componentsRef  = "#/components/"
)

type openAPIDocument struct {
	Info struct {
		Title       string `json:"title"`
		Version     string `json:"version"`
		Description string `json:"description"`
	} `json:"info"`
	Servers []struct {
		URL         string `json:"url"`
		Description string `json:"description"`
	} `json:"servers"`
	Security   []map[string][]string                 `json:"security"`
	Paths      map[string]map[string]json.RawMessage `json:"paths"`
	Components map[string]map[string]any             `json:"components"`
}

// operation is one REST operation of the contract.
type restOperation struct {
	method      string
	path        string
	pathParams  []any
	ID          string                `json:"operationId"`
	Summary     string                `json:"summary"`
	Description string                `json:"description"`
	Tags        []string              `json:"tags"`
	Parameters  []any                 `json:"parameters"`
	RequestBody jsonObject            `json:"requestBody"`
	Responses   map[string]jsonObject `json:"responses"`
	Security    []map[string][]string `json:"security"`
	Deprecated  bool                  `json:"deprecated"`
}

// anchor is the id of the operation's section.
func (endpoint restOperation) anchor() string {
	if endpoint.ID != "" {
		return "op-" + endpoint.ID
	}
	return "op-" + endpoint.method + "-" + strings.Trim(slugify(strings.ReplaceAll(endpoint.path, "/", "-")), "-")
}

// group names the resource an operation belongs to: the first path segment
// that is not a version ("/v1/domains/{id}" is "domains"); the console API is
// "console-<resource>".
func (endpoint restOperation) group() string {
	var segments []string
	for _, segment := range strings.Split(strings.Trim(endpoint.path, "/"), "/") {
		if isVersionSegment(segment) || strings.HasPrefix(segment, "{") {
			continue
		}
		segments = append(segments, segment)
		if segments[0] != "console" || len(segments) == 2 {
			break
		}
	}
	if len(segments) == 0 {
		return "general"
	}
	group := strings.Trim(slugify(strings.NewReplacer(":", "-", ".", "-").Replace(strings.Join(segments, "-"))), "-")
	if group == "" {
		return "general"
	}
	return group
}

func isVersionSegment(segment string) bool {
	if len(segment) < 2 || segment[0] != 'v' {
		return false
	}
	for _, char := range segment[1:] {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func parseOpenAPI(data []byte) (*openAPIDocument, []restOperation, error) {
	var doc openAPIDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("docsite: parsing the OpenAPI document: %w", err)
	}
	var operations []restOperation
	paths := make([]string, 0, len(doc.Paths))
	for path := range doc.Paths {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		item := doc.Paths[path]
		var pathParams []any
		if raw, ok := item["parameters"]; ok {
			if err := json.Unmarshal(raw, &pathParams); err != nil {
				return nil, nil, fmt.Errorf("docsite: parameters of %s: %w", path, err)
			}
		}
		for _, method := range httpMethods {
			raw, ok := item[method]
			if !ok {
				continue
			}
			endpoint := restOperation{method: method, path: path, pathParams: pathParams}
			if err := json.Unmarshal(raw, &endpoint); err != nil {
				return nil, nil, fmt.Errorf("docsite: %s %s: %w", strings.ToUpper(method), path, err)
			}
			operations = append(operations, endpoint)
		}
	}
	return &doc, operations, nil
}

// countOperations returns the number of REST operations, or 0 when the
// document does not parse (Build reports that error itself).
func countOperations(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	_, operations, err := parseOpenAPI(data)
	if err != nil {
		return 0
	}
	return len(operations)
}

// restRenderer renders the REST pages of one document.
type restRenderer struct {
	doc     *openAPIDocument
	schemas schemaRenderer
	page    string // site path of the page being rendered
}

func newRESTRenderer(doc *openAPIDocument) *restRenderer {
	renderer := &restRenderer{doc: doc}
	renderer.schemas = schemaRenderer{
		resolve: renderer.resolve,
		target:  renderer.target,
	}
	return renderer
}

// resolve follows a "#/components/<kind>/<name>" reference.
func (r *restRenderer) resolve(ref string) jsonObject {
	kind, name, ok := strings.Cut(strings.TrimPrefix(ref, componentsRef), "/")
	if !ok || !strings.HasPrefix(ref, componentsRef) {
		return nil
	}
	return asObject(r.doc.Components[kind][name])
}

func (r *restRenderer) target(ref string) refTarget {
	name := ref[strings.LastIndex(ref, "/")+1:]
	if strings.HasPrefix(ref, componentsRef+"schemas/") {
		return refTarget{label: name, href: relativeLink(r.page, restSchemaPage+"#schema-"+name)}
	}
	return refTarget{label: name}
}

// deref returns the object, replacing a top-level $ref by its target.
func (r *restRenderer) deref(object jsonObject) jsonObject {
	if ref, ok := object["$ref"].(string); ok {
		if target := r.resolve(ref); target != nil {
			return target
		}
	}
	return object
}

func buildREST(src Source) ([]page, error) {
	if len(src.OpenAPI) == 0 {
		return nil, nil
	}
	doc, operations, err := parseOpenAPI(src.OpenAPI)
	if err != nil {
		return nil, err
	}
	byGroup := map[string][]restOperation{}
	for index := range operations {
		group := operations[index].group()
		byGroup[group] = append(byGroup[group], operations[index])
	}
	groups := make([]string, 0, len(byGroup))
	for group := range byGroup {
		groups = append(groups, group)
	}
	sort.Strings(groups)

	renderer := newRESTRenderer(doc)
	pages := []page{renderer.indexPage(groups, byGroup)}
	for _, group := range groups {
		pages = append(pages, renderer.groupPage(group, byGroup[group]))
	}
	pages = append(pages, renderer.schemasPage())
	return pages, nil
}

func groupPagePath(group string) string { return restDir + group + ".html" }

func (r *restRenderer) indexPage(groups []string, byGroup map[string][]restOperation) page {
	r.page = restDir + "index.html"
	parts := make([]markup, 0, 4+len(r.doc.Servers)+2*len(groups))
	parts = append(parts, simple("h1", r.doc.Info.Title+" "+r.doc.Info.Version), paragraphs(r.doc.Info.Description))
	for _, server := range r.doc.Servers {
		parts = append(parts, element("p", nil, text("Base URL: "), code(server.URL)))
	}
	parts = append(parts, r.authenticationSection(), conventionsSection())
	for _, group := range groups {
		rows := make([][]markup, 0, len(byGroup[group]))
		for index := range byGroup[group] {
			endpoint := byGroup[group][index]
			href := relativeLink(r.page, groupPagePath(group)+"#"+endpoint.anchor())
			rows = append(rows, []markup{
				code(strings.ToUpper(endpoint.method)),
				anchorLink(href, code(endpoint.path)),
				text(endpoint.Summary),
			})
		}
		parts = append(parts,
			element("h2", []attr{{"id", "group-" + group}}, anchorLink(relativeLink(r.page, groupPagePath(group)), text(group))),
			table("Operations of "+group, []string{"Method", "Path", "Summary"}, rows))
	}
	parts = append(parts, element("p", nil, anchorLink(relativeLink(r.page, restSchemaPage), text("All schemas"))))
	return page{path: r.page, title: "REST API", section: sectionREST, body: concat(parts...)}
}

func (r *restRenderer) authenticationSection() markup {
	schemes := r.doc.Components["securitySchemes"]
	names := make([]string, 0, len(schemes))
	for name := range schemes {
		names = append(names, name)
	}
	sort.Strings(names)
	rows := make([][]markup, 0, len(names))
	for _, name := range names {
		scheme := asObject(schemes[name])
		rows = append(rows, []markup{code(name), text(describeScheme(scheme)), text(stringValue(scheme, "description"))})
	}
	return concat(
		simple("h2", "Authentication"),
		paragraphs("Each operation lists the schemes it accepts. Scopes a key needs are named in the operation's summary and in the guides."),
		table("Security schemes", []string{"Scheme", "Kind", "Description"}, rows),
	)
}

func describeScheme(scheme jsonObject) string {
	kind := stringValue(scheme, "type")
	switch kind {
	case "http":
		return "HTTP " + stringValue(scheme, "scheme")
	case "apiKey":
		return "API key in " + stringValue(scheme, "in") + " " + stringValue(scheme, "name")
	default:
		return kind
	}
}

// conventionsSection states the conventions every operation shares. The
// details live in docs/API.md, which the site also renders as a guide.
func conventionsSection() markup {
	rows := [][]markup{
		{code("Idempotency-Key"), text("Request header. Operations that create or send take it; a retry with the same key and body returns the original response.")},
		{code("RateLimit-Limit"), text("Response header: the request budget of the current window.")},
		{code("RateLimit-Remaining"), text("Response header: requests left in the window.")},
		{code("RateLimit-Reset"), text("Response header: seconds until the window resets.")},
		{code("Retry-After"), text("Response header on 429 and 503: seconds to wait before retrying.")},
		{code("X-Request-Id"), text("Response header: correlation id; quote it when asking for support.")},
	}
	return concat(
		simple("h2", "Conventions"),
		paragraphs("Errors are RFC 9457 problem documents (application/problem+json) with a stable reason code; see the Errors section."),
		table("Headers shared by the API", []string{"Header", "Meaning"}, rows),
	)
}

func (r *restRenderer) groupPage(group string, operations []restOperation) page {
	r.page = groupPagePath(group)
	parts := make([]markup, 1, 1+len(operations))
	parts[0] = simple("h1", "REST API: "+group)
	for index := range operations {
		parts = append(parts, r.operationSection(operations[index]))
	}
	return page{path: r.page, title: "REST API: " + group, section: sectionREST, body: concat(parts...)}
}

func (r *restRenderer) operationSection(endpoint restOperation) markup {
	heading := element("h3", []attr{{"id", endpoint.anchor()}},
		withClass("span", "method", text(strings.ToUpper(endpoint.method))), code(endpoint.path))
	parts := []markup{heading}
	if endpoint.Deprecated {
		parts = append(parts, element("p", nil, withClass("span", "badge", text("deprecated"))))
	}
	parts = append(parts, simple("p", endpoint.Summary), paragraphs(endpoint.Description))
	if endpoint.ID != "" {
		parts = append(parts, element("p", nil, text("Operation id: "), code(endpoint.ID)))
	}
	parts = append(parts, r.securityLine(endpoint), r.parametersTable(endpoint), r.requestBody(endpoint), r.responsesTable(endpoint))
	return withClass("section", "operation", parts...)
}

func (r *restRenderer) securityLine(endpoint restOperation) markup {
	requirements := endpoint.Security
	if requirements == nil {
		requirements = r.doc.Security
	}
	if len(requirements) == 0 {
		return element("p", nil, text("Authentication: "), strongText("none (public)"))
	}
	alternatives := make([]string, 0, len(requirements))
	for _, requirement := range requirements {
		names := make([]string, 0, len(requirement))
		for name, scopes := range requirement {
			if len(scopes) > 0 {
				name += " (" + strings.Join(scopes, ", ") + ")"
			}
			names = append(names, name)
		}
		sort.Strings(names)
		alternatives = append(alternatives, strings.Join(names, " and "))
	}
	return element("p", nil, text("Authentication: "), strongText(strings.Join(alternatives, " or ")))
}

func strongText(content string) markup { return simple("strong", content) }

func (r *restRenderer) parametersTable(endpoint restOperation) markup {
	all := append(slices.Clone(endpoint.pathParams), endpoint.Parameters...)
	if len(all) == 0 {
		return ""
	}
	rows := make([][]markup, 0, len(all))
	for _, entry := range all {
		parameter := r.deref(asObject(entry))
		requirement := "optional"
		if parameter["required"] == true {
			requirement = "required"
		}
		schema := asObject(parameter["schema"])
		rows = append(rows, []markup{
			code(stringValue(parameter, "name")),
			text(stringValue(parameter, "in")),
			text(requirement),
			r.schemas.typeLabel(schema),
			concat(text(stringValue(parameter, "description")), constraintNote(schema)),
		})
	}
	return table("Parameters", []string{"Name", "In", "Required", "Type", "Description"}, rows)
}

func constraintNote(schema jsonObject) markup {
	limits := constraints(schema)
	if len(limits) == 0 {
		return ""
	}
	return withClass("div", "meta", text(strings.Join(limits, "; ")))
}

func (r *restRenderer) requestBody(endpoint restOperation) markup {
	if endpoint.RequestBody == nil {
		return ""
	}
	body := r.deref(endpoint.RequestBody)
	parts := []markup{simple("h4", "Request body")}
	if body["required"] == true {
		parts = append(parts, simple("p", "Required."))
	}
	parts = append(parts, r.contentSections(body, "Request body fields")...)
	return concat(parts...)
}

// contentSections renders each media type of a body: its type label and the
// property table of its schema.
func (r *restRenderer) contentSections(holder jsonObject, caption string) []markup {
	content := asObject(holder["content"])
	mediaTypes := make([]string, 0, len(content))
	for mediaType := range content {
		mediaTypes = append(mediaTypes, mediaType)
	}
	sort.Strings(mediaTypes)
	parts := make([]markup, 0, 2*len(mediaTypes))
	for _, mediaType := range mediaTypes {
		schema := asObject(asObject(content[mediaType])["schema"])
		parts = append(parts,
			element("p", nil, code(mediaType), text(": "), r.schemas.typeLabel(schema)),
			r.schemas.propertyTable(caption+" ("+mediaType+")", schema))
	}
	return parts
}

func (r *restRenderer) responsesTable(endpoint restOperation) markup {
	statuses := make([]string, 0, len(endpoint.Responses))
	for status := range endpoint.Responses {
		statuses = append(statuses, status)
	}
	sort.Slice(statuses, func(a, b int) bool { return statusLess(statuses[a], statuses[b]) })

	rows := make([][]markup, 0, len(statuses))
	var details []markup
	for _, status := range statuses {
		response := r.deref(endpoint.Responses[status])
		rows = append(rows, []markup{
			code(status),
			text(stringValue(response, "description")),
			r.responseBodyLabels(response),
			r.responseHeaders(response),
		})
		if strings.HasPrefix(status, "2") {
			details = append(details, r.contentSections(response, "Response "+status+" fields")...)
		}
	}
	return concat(append([]markup{
		simple("h4", "Responses"),
		table("Status codes", []string{"Status", "Meaning", "Body", "Headers"}, rows),
	}, details...)...)
}

func statusLess(a, b string) bool {
	if a == "default" || b == "default" {
		return b == "default" && a != "default"
	}
	return a < b
}

func (r *restRenderer) responseBodyLabels(response jsonObject) markup {
	content := asObject(response["content"])
	mediaTypes := make([]string, 0, len(content))
	for mediaType := range content {
		mediaTypes = append(mediaTypes, mediaType)
	}
	sort.Strings(mediaTypes)
	labels := make([]markup, 0, len(mediaTypes))
	for _, mediaType := range mediaTypes {
		schema := asObject(asObject(content[mediaType])["schema"])
		labels = append(labels, element("div", nil, code(mediaType), text(" "), r.schemas.typeLabel(schema)))
	}
	return concat(labels...)
}

func (r *restRenderer) responseHeaders(response jsonObject) markup {
	headers := asObject(response["headers"])
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	items := make([]markup, 0, len(names))
	for _, name := range names {
		header := r.deref(asObject(headers[name]))
		items = append(items, element("div", nil, code(name), text(": "+stringValue(header, "description"))))
	}
	return concat(items...)
}

func (r *restRenderer) schemasPage() page {
	r.page = restSchemaPage
	schemas := r.doc.Components["schemas"]
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]markup, 1, 1+len(names))
	parts[0] = simple("h1", "REST schemas")
	for _, name := range names {
		schema := asObject(schemas[name])
		parts = append(parts, withClass("section", "message",
			element("h2", []attr{{"id", "schema-" + name}}, text(name)),
			element("p", nil, r.schemas.typeLabel(schema)),
			paragraphs(stringValue(schema, "description")),
			r.schemas.propertyTable("Fields of "+name, schema),
			rawJSON("JSON Schema of "+name, schema)))
	}
	return page{path: r.page, title: "REST schemas", section: sectionREST, body: concat(parts...)}
}
