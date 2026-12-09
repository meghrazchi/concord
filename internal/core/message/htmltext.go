package message

import (
	"strings"

	"golang.org/x/net/html"
)

// blockTags start a new line in the generated text.
var blockTags = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "table": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"ul": true, "ol": true, "blockquote": true, "hr": true, "section": true, "article": true,
}

// textRenderer accumulates the plain-text rendering of an HTML document.
type textRenderer struct {
	out  strings.Builder
	line strings.Builder
	skip int
	href string
}

func (t *textRenderer) flush() {
	if s := strings.Join(strings.Fields(t.line.String()), " "); s != "" {
		t.out.WriteString(s)
		t.out.WriteString("\n")
	}
	t.line.Reset()
}

func (t *textRenderer) tag(z *html.Tokenizer, tt html.TokenType) {
	name, hasAttr := z.TagName()
	switch tag := string(name); {
	case tag == "script" || tag == "style" || tag == "head" || tag == "title":
		t.skip = adjustSkip(t.skip, tt)
	case tag == "a" && tt == html.StartTagToken:
		t.href = attr(z, hasAttr, "href")
	case tag == "a" && tt == html.EndTagToken:
		if t.href != "" && !strings.HasPrefix(t.href, "#") {
			t.line.WriteString(" (" + t.href + ") ")
		}
		t.href = ""
	case blockTags[tag]:
		t.flush()
	case tag == "td" || tag == "th" || tag == "img":
		t.line.WriteString(" ")
	}
}

// htmlToText renders a plain-text alternative of an HTML body: text content
// with block elements on their own lines, link targets in parentheses, and
// script, style and head content dropped.
func htmlToText(src string) string {
	tokenizer := html.NewTokenizer(strings.NewReader(src))
	renderer := &textRenderer{}
	for {
		switch tt := tokenizer.Next(); tt {
		case html.ErrorToken:
			renderer.flush()
			return strings.TrimRight(renderer.out.String(), "\n") + "\n"
		case html.TextToken:
			if renderer.skip == 0 {
				renderer.line.Write(tokenizer.Text())
			}
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			renderer.tag(tokenizer, tt)
		case html.CommentToken, html.DoctypeToken:
		}
	}
}

func adjustSkip(skip int, tt html.TokenType) int {
	switch tt {
	case html.StartTagToken:
		return skip + 1
	case html.EndTagToken:
		return max(skip-1, 0)
	default:
		return skip
	}
}

func attr(z *html.Tokenizer, more bool, want string) string {
	for more {
		var k, v []byte
		k, v, more = z.TagAttr()
		if string(k) == want {
			return string(v)
		}
	}
	return ""
}
