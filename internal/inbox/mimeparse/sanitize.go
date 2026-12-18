package mimeparse

import (
	"html"
	"net/url"
	"strings"

	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// allowedTags are the elements SanitizeHTML keeps (with no attributes
// unless listed in allowedAttrs).
var allowedTags = map[atom.Atom]bool{
	atom.P: true, atom.Br: true, atom.Div: true, atom.Span: true, atom.A: true, atom.B: true, atom.Strong: true,
	atom.I: true, atom.Em: true, atom.U: true, atom.Ul: true, atom.Ol: true, atom.Li: true, atom.Table: true,
	atom.Thead: true, atom.Tbody: true, atom.Tr: true, atom.Td: true, atom.Th: true, atom.Blockquote: true,
	atom.Pre: true, atom.Code: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true,
	atom.H6: true, atom.Hr: true, atom.Img: true, atom.Small: true, atom.Sub: true, atom.Sup: true,
}

// droppedContent are elements removed together with their content.
var droppedContent = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Iframe: true, atom.Object: true, atom.Embed: true,
	atom.Noscript: true, atom.Template: true, atom.Svg: true, atom.Math: true, atom.Head: true,
	atom.Title: true, atom.Frameset: true, atom.Frame: true, atom.Textarea: true, atom.Select: true,
}

// voidTags have no end tag.
var voidTags = map[atom.Atom]bool{atom.Br: true, atom.Hr: true, atom.Img: true}

// SanitizeHTML returns an allowlist-sanitized copy of untrusted HTML, at
// most maxBytes long: only the elements of a strict allowlist survive, the
// only attributes kept are a[href] (http, https, mailto), img[src] (https
// and cid) and img[alt], every other attribute (event handlers, style,
// class) is dropped, and script, style, iframe, object and similar
// elements are removed with their content. Text is re-escaped. The result
// is still untrusted content to be rendered sandboxed; it is not a CSP.
func SanitizeHTML(in string, maxBytes int) string {
	var cleaner sanitizer
	z := xhtml.NewTokenizer(strings.NewReader(in))
	z.SetMaxBuf(1 << 20)
	for cleaner.b.Len() < maxBytes {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			break // io.EOF, or the tokenizer's buffer limit: stop either way
		}
		tok := z.Token()
		switch tt {
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			cleaner.start(tok, tt == xhtml.StartTagToken)
		case xhtml.EndTagToken:
			cleaner.end(tok)
		case xhtml.TextToken:
			if cleaner.skip == 0 {
				cleaner.b.WriteString(escapeText(tok.Data))
			}
		default: // comments, doctype: dropped
		}
	}
	return clip(cleaner.b.String(), maxBytes)
}

// sanitizer is the state of one SanitizeHTML pass.
type sanitizer struct {
	b        strings.Builder
	skip     int // depth inside a dropped element
	skipAtom atom.Atom
}

// start handles a start tag; open is false for a self-closing tag.
func (sz *sanitizer) start(tok xhtml.Token, open bool) {
	if sz.skip > 0 {
		if tok.DataAtom == sz.skipAtom && open {
			sz.skip++
		}
		return
	}
	if droppedContent[tok.DataAtom] || tok.DataAtom == 0 && isDroppedName(tok.Data) {
		if open && !voidTags[tok.DataAtom] {
			sz.skip, sz.skipAtom = 1, tok.DataAtom
		}
		return
	}
	if allowedTags[tok.DataAtom] {
		sz.b.WriteString(startTag(tok))
	}
}

// end handles an end tag.
func (sz *sanitizer) end(tok xhtml.Token) {
	if sz.skip > 0 {
		if tok.DataAtom == sz.skipAtom {
			sz.skip--
		}
		return
	}
	if allowedTags[tok.DataAtom] && !voidTags[tok.DataAtom] {
		sz.b.WriteString("</" + tok.DataAtom.String() + ">")
	}
}

func isDroppedName(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "script") || strings.Contains(n, "style")
}

// startTag renders an allowed start tag with its allowed attributes.
func startTag(tok xhtml.Token) string {
	var rendered strings.Builder
	rendered.WriteString("<" + tok.DataAtom.String())
	for _, attribute := range tok.Attr {
		if attribute.Namespace != "" {
			continue
		}
		key := strings.ToLower(attribute.Key)
		var ok bool
		switch {
		case tok.DataAtom == atom.A && key == "href":
			ok = safeURL(attribute.Val, "http", "https", "mailto")
		case tok.DataAtom == atom.Img && key == "src":
			ok = safeURL(attribute.Val, "https", "cid")
		case tok.DataAtom == atom.Img && key == "alt":
			ok = true
		}
		if ok {
			rendered.WriteString(" " + key + `="` + escapeText(attribute.Val) + `"`)
		}
	}
	if voidTags[tok.DataAtom] {
		rendered.WriteString(" /")
	}
	rendered.WriteString(">")
	return rendered.String()
}

// escapeText escapes s for HTML text or a quoted attribute value. Invalid
// UTF-8 becomes U+FFFD, so the output is always valid UTF-8 and clip never
// has to walk back over stray bytes. Line breaks are normalized ("\r\n"
// and a lone "\r" become "\n"), the way the HTML tokenizer normalizes its
// input: a carriage return decoded from a character reference (&#13;)
// would otherwise survive this pass and turn into "\n" on the next one, so
// sanitizing twice would not be stable.
func escapeText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if strings.ContainsRune(s, '\r') {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	return html.EscapeString(s)
}

// safeURL reports whether raw is an absolute URL with one of schemes.
func safeURL(raw string, schemes ...string) bool {
	if len(raw) > 2048 || strings.ContainsAny(raw, "\x00\r\n\t") {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	s := strings.ToLower(u.Scheme)
	for _, want := range schemes {
		if s == want {
			return true
		}
	}
	return false
}
