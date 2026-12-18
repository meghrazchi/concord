package docsite

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/tools"
)

// Source is everything the site is generated from.
type Source struct {
	// OpenAPI is the REST contract (internal/httpapi/openapi.json).
	OpenAPI []byte
	// ProtoImage is a buf image (descriptors with source info) of the
	// ConnectRPC contracts.
	ProtoImage *descriptorpb.FileDescriptorSet
	// ProtoPackagePrefix selects which packages of the image are documented
	// (the image also holds imported files such as google.protobuf).
	ProtoPackagePrefix string
	// Tools is the tool registry's catalog.
	Tools []tools.Tool
	// Reasons is the error reason table.
	Reasons []reason.Info
	// Guides are hand-written Markdown guides, rendered as they are.
	Guides []Guide
	// RepositoryURL is the browse URL of the repository; relative links in
	// guides that point outside the site go to files below it.
	RepositoryURL string
	// Version is shown in the footer, for example "0.7.1".
	Version string
}

// Guide is one hand-written Markdown document.
type Guide struct {
	// Slug names the page (guides/<slug>.html), for example "api".
	Slug string
	// SourcePath is the repository path of the Markdown file, for example
	// "docs/API.md". Relative links in the guide are resolved against it.
	SourcePath string
	// Markdown is the document.
	Markdown string
}

// File is one generated file.
type File struct {
	// Path is the slash-separated path below the output directory.
	Path string
	// Data is the content.
	Data []byte
}

// page is one HTML page before it is wrapped in the layout.
type page struct {
	path    string
	title   string
	section string
	body    markup
}

// navigation sections, in display order.
const (
	sectionHome   = "home"
	sectionREST   = "rest"
	sectionRPC    = "rpc"
	sectionTools  = "tools"
	sectionErrors = "errors"
	sectionGuides = "guides"
)

type navItem struct{ section, label, target string }

var navItems = []navItem{
	{sectionHome, "Home", "index.html"},
	{sectionREST, "REST API", "rest/index.html"},
	{sectionRPC, "ConnectRPC", "rpc/index.html"},
	{sectionTools, "Agent tools", "tools/index.html"},
	{sectionErrors, "Errors", "errors.html"},
	{sectionGuides, "Guides", "guides/index.html"},
}

// Build renders the whole site. The result is sorted by path and the same
// for the same Source.
func Build(src Source) ([]File, error) {
	var pages []page
	builders := []func(Source) ([]page, error){buildREST, buildRPC, buildTools, buildErrors, buildGuides}
	for _, build := range builders {
		built, err := build(src)
		if err != nil {
			return nil, err
		}
		pages = append(pages, built...)
	}
	pages = append(pages, buildHome(src, pages))

	present := map[string]bool{}
	for _, p := range pages {
		present[p.section] = true
	}
	files := make([]File, 0, len(pages)+1)
	seen := map[string]bool{}
	for _, p := range pages {
		if seen[p.path] {
			return nil, fmt.Errorf("docsite: two pages are written to %s", p.path)
		}
		seen[p.path] = true
		data, err := renderLayout(p, present, src.Version)
		if err != nil {
			return nil, err
		}
		files = append(files, File{Path: p.path, Data: data})
	}
	files = append(files, File{Path: stylesheetPath, Data: []byte(stylesheet)})
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

var layoutTemplate = template.Must(template.New("layout").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="theme-color" content="#000000">
<title>{{.Title}} | Concord developer documentation</title>
<link rel="stylesheet" href="{{.Stylesheet}}">
</head>
<body>
<a class="skip-link" href="#content">Skip to the content</a>
<header class="site-header">
<nav aria-label="Primary">
<a class="brand" href="{{.HomeLink}}">Concord developers</a>
{{range .Nav}}<a href="{{.Href}}"{{if .Current}} aria-current="page"{{end}}>{{.Label}}</a>
{{end}}</nav>
</header>
<main id="content">
{{.Body}}
</main>
<footer class="site-footer">
<p>Concord developer documentation{{if .Version}}, version {{.Version}}{{end}}. Generated from the OpenAPI contract, the protobuf contracts and the tool registry.</p>
</footer>
</body>
</html>
`))

type layoutNav struct {
	Href, Label string
	Current     bool
}

func renderLayout(current page, present map[string]bool, version string) ([]byte, error) {
	var nav []layoutNav
	for _, item := range navItems {
		if item.section != sectionHome && !present[item.section] {
			continue
		}
		nav = append(nav, layoutNav{
			Href:    relativeLink(current.path, item.target),
			Label:   item.label,
			Current: item.section == current.section,
		})
	}
	var out bytes.Buffer
	err := layoutTemplate.Execute(&out, map[string]any{
		"Title":      current.title,
		"Stylesheet": relativeLink(current.path, stylesheetPath),
		"HomeLink":   relativeLink(current.path, "index.html"),
		"Nav":        nav,
		"Body":       current.body,
		"Version":    version,
	})
	if err != nil {
		return nil, fmt.Errorf("docsite: rendering %s: %w", current.path, err)
	}
	return out.Bytes(), nil
}

// buildHome renders the landing page, linking every section index.
func buildHome(src Source, pages []page) page {
	var cards []markup
	for _, item := range navItems[1:] {
		for _, p := range pages {
			if p.path == item.target {
				cards = append(cards, element("li", nil,
					element("h2", nil, anchorLink(relativeLink("index.html", item.target), text(item.label))),
					simple("p", summaryOf(item.section))))
				break
			}
		}
	}
	body := concat(
		simple("h1", "Concord developer documentation"),
		paragraphs("Concord is a multi-tenant email platform. Everything here is generated from the contracts the platform is built and tested against, so it cannot drift from them."),
		withClass("ul", "card-list", cards...),
		simple("p", fmt.Sprintf("%d REST operations, %d tools and %d error reasons are documented.",
			countOperations(src.OpenAPI), len(src.Tools), len(src.Reasons))),
	)
	return page{path: "index.html", title: "Home", section: sectionHome, body: body}
}

func summaryOf(section string) string {
	switch section {
	case sectionREST:
		return "Every operation of the public REST API: parameters, bodies, responses, authentication."
	case sectionRPC:
		return "The ConnectRPC services and messages of the Mail Core."
	case sectionTools:
		return "The tools AI agents can call over MCP and the tool-calling endpoints: scopes, risk, schemas."
	case sectionErrors:
		return "Stable error reason codes with their HTTP status, retry advice and fix."
	case sectionGuides:
		return "Hand-written guides: conventions, SMTP, integrations, MCP."
	default:
		return ""
	}
}

// Write writes files below dir, creating it when needed and replacing files
// that are already there. It refuses a path that would leave dir.
func Write(dir string, files []File) error {
	if dir == "" {
		return errors.New("docsite: no output directory")
	}
	for _, file := range files {
		target := filepath.Join(dir, filepath.FromSlash(file.Path))
		if rel, err := filepath.Rel(dir, target); err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("docsite: %s leaves the output directory", file.Path)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return fmt.Errorf("docsite: creating directory: %w", err)
		}
		if err := os.WriteFile(target, file.Data, 0o600); err != nil {
			return fmt.Errorf("docsite: writing %s: %w", file.Path, err)
		}
	}
	return nil
}
