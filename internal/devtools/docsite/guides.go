package docsite

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
)

const guidesDir = "guides/"

func guidePagePath(slug string) string { return guidesDir + slug + ".html" }

func buildGuides(src Source) ([]page, error) {
	if len(src.Guides) == 0 {
		return nil, nil
	}
	guides := append([]Guide(nil), src.Guides...)
	sort.Slice(guides, func(a, b int) bool { return guides[a].Slug < guides[b].Slug })
	slugBySource := map[string]string{}
	for _, guide := range guides {
		if guide.Slug == "" || slugify(guide.Slug) != guide.Slug {
			return nil, fmt.Errorf("docsite: guide slug %q must be lower case letters, digits and hyphens", guide.Slug)
		}
		if guide.SourcePath == "" {
			return nil, errors.New("docsite: guide " + guide.Slug + " has no source path")
		}
		slugBySource[guide.SourcePath] = guide.Slug
	}

	var pages []page
	rows := make([][]markup, 0, len(guides))
	for _, guide := range guides {
		links := markdownLinks{
			page:          guidePagePath(guide.Slug),
			sourcePath:    guide.SourcePath,
			slugBySource:  slugBySource,
			repositoryURL: src.RepositoryURL,
		}
		rendered := renderMarkdown(guide.Markdown, links)
		pages = append(pages, page{path: links.page, title: rendered.title, section: sectionGuides, body: rendered.body})
		rows = append(rows, []markup{
			anchorLink(relativeLink(guidesDir+"index.html", links.page), text(rendered.title)),
			code(guide.SourcePath),
		})
	}
	index := concat(
		simple("h1", "Guides"),
		paragraphs("Hand-written guides, rendered from the Markdown files in the repository."),
		table("Guides", []string{"Guide", "Source"}, rows),
	)
	return append([]page{{path: guidesDir + "index.html", title: "Guides", section: sectionGuides, body: index}}, pages...), nil
}

// markdownLinks decides where a Markdown link goes.
type markdownLinks struct {
	page          string
	sourcePath    string
	slugBySource  map[string]string
	repositoryURL string
}

// destination returns the href for a Markdown link target and whether the
// target may be linked at all. Only http(s), mailto, in-page and repository
// relative targets are linked; anything else (javascript:, data:) is not.
func (l markdownLinks) destination(target string) (string, bool) {
	target = strings.TrimSpace(target)
	switch {
	case target == "":
		return "", false
	case strings.HasPrefix(target, "#"):
		return "#" + slugify(target[1:]), true
	case hasScheme(target, "https"), hasScheme(target, "http"), hasScheme(target, "mailto"):
		return target, true
	case strings.Contains(target, ":") || strings.HasPrefix(target, "//"):
		return "", false
	}
	filePart, fragment, _ := strings.Cut(target, "#")
	resolved := path.Join(path.Dir(l.sourcePath), filePart)
	if slug, ok := l.slugBySource[resolved]; ok {
		link := relativeLink(l.page, guidePagePath(slug))
		if fragment != "" {
			link += "#" + slugify(fragment)
		}
		return link, true
	}
	if l.repositoryURL == "" || strings.HasPrefix(resolved, "..") {
		return "", false
	}
	return strings.TrimSuffix(l.repositoryURL, "/") + "/blob/main/" + resolved + fragmentSuffix(fragment), true
}

func fragmentSuffix(fragment string) string {
	if fragment == "" {
		return ""
	}
	return "#" + fragment
}

func hasScheme(target, scheme string) bool {
	return len(target) > len(scheme)+1 && strings.EqualFold(target[:len(scheme)+1], scheme+":")
}
