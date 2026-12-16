package docsite

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLinks() markdownLinks {
	return markdownLinks{
		page:          "guides/a.html",
		sourcePath:    "docs/A.md",
		slugBySource:  map[string]string{"docs/A.md": "a", "docs/B.md": "b"},
		repositoryURL: "https://github.com/example/repo/",
	}
}

func TestRenderMarkdown(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		source string
		want   string
	}{
		"heading with id":                {"## Two words", `<h2 id="two-words">Two words</h2>`},
		"repeated heading ids":           {"## Same\n\n## Same\n", `<h2 id="same">Same</h2><h2 id="same-1">Same</h2>`},
		"paragraph joins lines":          {"one\ntwo\n\nthree", `<p>one two</p><p>three</p>`},
		"inline code keeps markers":      {"a `x*y*` b", `<p>a <code>x*y*</code> b</p>`},
		"bold and emphasis":              {"**b** and *e*", `<p><strong>b</strong> and <em>e</em></p>`},
		"unmatched markers are text":     {"a * b ** c ` d [e", `<p>a * b ** c ` + "`" + ` d [e</p>`},
		"backslash escapes":              {`\*not\* \| pipe`, `<p>*not* | pipe</p>`},
		"html is text":                   {"<div onclick=x>hi</div>", `<p>&lt;div onclick=x&gt;hi&lt;/div&gt;</p>`},
		"fenced code":                    {"```go\nx := <b>\n```\nafter", `<pre><code class="language-go">x := &lt;b&gt;</code></pre><p>after</p>`},
		"unterminated fence":             {"```\ncode", `<pre><code>code</code></pre>`},
		"rule":                           {"---", `<hr>`},
		"quote":                          {"> quoted\n> more", `<blockquote><p>quoted more</p></blockquote>`},
		"bullet list":                    {"- a\n- b", `<ul><li>a</li><li>b</li></ul>`},
		"ordered list with continuation": {"1. a\n   cont\n2. b", `<ol><li>a cont</li><li>b</li></ol>`},
		"nested list":                    {"- a\n  - b\n  - c\n- d", `<ul><li>a<ul><li>b</li><li>c</li></ul></li><li>d</li></ul>`},
		"image is its alt text":          {"![alt](x.png)", `<p>alt</p>`},
		"autolink":                       {"<https://example.com/x>", `<p><a href="https://example.com/x">https://example.com/x</a></p>`},
		"bracket without target":         {"[not a link] done", `<p>[not a link] done</p>`},
		"link":                           {"[t](https://e.com/a?b=1&c=2)", `<p><a href="https://e.com/a?b=1&amp;c=2">t</a></p>`},
		"link with title":                {`[t](https://e.com "title")`, `<p><a href="https://e.com">t</a></p>`},
		"in-page link":                   {"[t](#Some-Heading)", `<p><a href="#some-heading">t</a></p>`},
		"link to guide":                  {"[t](./B.md#part)", `<p><a href="b.html#part">t</a></p>`},
		"link to repository file":        {"[t](../internal/x.go#L3)", `<p><a href="https://github.com/example/repo/blob/main/internal/x.go#L3">t</a></p>`},
		"link outside the repository":    {"[t](../../etc/passwd)", `<p>t</p>`},
		"script link is text":            {"[t](javascript:alert(1))", `<p>t</p>`},
		"empty link target":              {"[t]()", `<p>t</p>`},
		"table":                          {"| A | B |\n| --- | :-: |\n| `a|b` | x \\| y |\n| 1 | 2 |\n\nafter", `<div class="table-scroll"><table><thead><tr><th scope="col">A</th><th scope="col">B</th></tr></thead><tbody><tr><td><code>a|b</code></td><td>x | y</td></tr><tr><td>1</td><td>2</td></tr></tbody></table></div><p>after</p>`},
		"paragraph stops at a list":      {"text\n- item", `<p>text</p><ul><li>item</li></ul>`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, string(renderMarkdown(tc.source, testLinks()).body))
		})
	}
}

func TestRenderMarkdownTitle(t *testing.T) {
	t.Parallel()
	rendered := renderMarkdown("intro\n\n# The `Title` of [it](x.md)\n\n# Second\n", testLinks())
	assert.Equal(t, "The Title of it", rendered.title)
	assert.Empty(t, renderMarkdown("no heading", testLinks()).title)
}

func TestRenderMarkdownKeepsEveryRepositoryGuide(t *testing.T) {
	t.Parallel()
	for _, guide := range repositoryGuides {
		source := readRepositoryFile(t, guide.SourcePath)
		rendered := renderMarkdown(source, testLinks())
		require.NotEmpty(t, rendered.title, guide.SourcePath)
		html := string(rendered.body)
		assert.NotContains(t, html, "<script", guide.SourcePath)
		assert.NotContains(t, html, `href="javascript:`, guide.SourcePath)
		// Unrendered markers mean the renderer did not understand a construct.
		assert.NotContains(t, html, "**", guide.SourcePath)
		assert.NotContains(t, html, "```", guide.SourcePath)
		assert.NotContains(t, html, "| --- |", guide.SourcePath)
	}
}

func TestMarkdownLinkDestinationWithoutRepositoryURL(t *testing.T) {
	t.Parallel()
	links := testLinks()
	links.repositoryURL = ""
	_, ok := links.destination("../internal/x.go")
	assert.False(t, ok, "a repository file cannot be linked without a repository URL")
	href, ok := links.destination("mailto:a@example.com")
	assert.True(t, ok)
	assert.Equal(t, "mailto:a@example.com", href)
	_, ok = links.destination("//evil.example/x")
	assert.False(t, ok)
	_, ok = links.destination("data:text/html,x")
	assert.False(t, ok)
}

func TestSplitTableRow(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"a", "b"}, splitTableRow("| a | b |"))
	assert.Equal(t, []string{"a", "b"}, splitTableRow("a | b"))
	assert.Equal(t, []string{"a|b", "c"}, splitTableRow(`a\|b | c`))
	assert.Equal(t, []string{"`x|y`", "c"}, splitTableRow("`x|y` | c"))
	assert.Equal(t, []string{"a", "b|"}, splitTableRow(`| a | b\||`))
}

func TestHeadingIDsMatchInPageLinks(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "2-conventions--errors", slugify("2. Conventions & errors"))
	assert.Equal(t, "a_b--c", slugify("A_b -C!"))
	assert.False(t, strings.ContainsAny(slugify("<script>"), "<>"))
}
