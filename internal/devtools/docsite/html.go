package docsite

import (
	"html"
	"html/template"
	"path"
	"strings"
)

// markup is HTML this package built itself. Text from any source is turned
// into markup only through text, which escapes it.
type markup = template.HTML

// text escapes s so it can be placed in markup.
func text(s string) markup { return markup(html.EscapeString(s)) }

// concat joins pieces of markup.
func concat(pieces ...markup) markup {
	var builder strings.Builder
	for _, piece := range pieces {
		builder.WriteString(string(piece))
	}
	return markup(builder.String())
}

// attr is one HTML attribute; the value is always escaped.
type attr struct{ name, value string }

// element renders <tag attrs>children</tag>.
func element(tag string, attrs []attr, children ...markup) markup {
	var builder strings.Builder
	builder.WriteString("<" + tag)
	for _, a := range attrs {
		builder.WriteString(" " + a.name + `="` + html.EscapeString(a.value) + `"`)
	}
	builder.WriteString(">")
	for _, child := range children {
		builder.WriteString(string(child))
	}
	builder.WriteString("</" + tag + ">")
	return markup(builder.String())
}

// simple renders an element without attributes around escaped text.
func simple(tag, content string) markup { return element(tag, nil, text(content)) }

// code renders escaped text in <code>.
func code(content string) markup { return simple("code", content) }

// withClass renders an element with a class attribute.
func withClass(tag, class string, children ...markup) markup {
	return element(tag, []attr{{"class", class}}, children...)
}

// anchorLink renders a link to href, which has been computed by relativeLink
// or is an absolute URL.
func anchorLink(href string, label markup) markup {
	return element("a", []attr{{"href", href}}, label)
}

// relativeLink returns the URL that points from the page at fromPage to
// target, both site paths such as "rest/domains.html#listDomains".
func relativeLink(fromPage, target string) string {
	targetPath, fragment, hasFragment := strings.Cut(target, "#")
	link := path.Base(fromPage)
	if targetPath != "" {
		link = relativePath(path.Dir(fromPage), targetPath)
	}
	if hasFragment {
		return link + "#" + fragment
	}
	return link
}

func relativePath(fromDir, target string) string {
	fromParts := splitDir(fromDir)
	targetParts := strings.Split(target, "/")
	shared := 0
	for shared < len(fromParts) && shared < len(targetParts)-1 && fromParts[shared] == targetParts[shared] {
		shared++
	}
	up := strings.Repeat("../", len(fromParts)-shared)
	return up + strings.Join(targetParts[shared:], "/")
}

func splitDir(dir string) []string {
	if dir == "." || dir == "" {
		return nil
	}
	return strings.Split(dir, "/")
}

// table renders an accessible table: a caption, column headers with scope.
func table(caption string, headers []string, rows [][]markup) markup {
	headerCells := make([]markup, len(headers))
	for index, header := range headers {
		headerCells[index] = element("th", []attr{{"scope", "col"}}, text(header))
	}
	bodyRows := make([]markup, len(rows))
	for index, row := range rows {
		cells := make([]markup, len(row))
		for cellIndex, cell := range row {
			cells[cellIndex] = element("td", nil, cell)
		}
		bodyRows[index] = element("tr", nil, cells...)
	}
	return withClass("div", "table-scroll", element("table", nil,
		simple("caption", caption),
		element("thead", nil, element("tr", nil, headerCells...)),
		element("tbody", nil, bodyRows...),
	))
}

// paragraphs renders plain text as paragraphs, split at blank lines.
func paragraphs(content string) markup {
	var out []markup
	for _, block := range strings.Split(strings.TrimSpace(content), "\n\n") {
		block = strings.TrimSpace(block)
		if block != "" {
			out = append(out, simple("p", block))
		}
	}
	return concat(out...)
}

// slugify turns a heading or name into a stable id: lower case letters and
// digits, with runs of anything else becoming one hyphen. It matches the ids
// GitHub gives headings, so in-page links in the guides keep working.
func slugify(heading string) string {
	var builder strings.Builder
	for _, char := range strings.ToLower(heading) {
		switch {
		case char >= 'a' && char <= 'z', char >= '0' && char <= '9', char == '_':
			builder.WriteRune(char)
		case char == ' ' || char == '-':
			builder.WriteRune('-')
		}
	}
	return builder.String()
}
