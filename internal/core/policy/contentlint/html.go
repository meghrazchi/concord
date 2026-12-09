package contentlint

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"strconv"
	"strings"

	"golang.org/x/net/html"
)

// Bounds of the HTML walk that are not configurable.
const (
	// maxTokenBuf bounds one token (a huge text run or tag); larger
	// tokens stop the walk with CONTENT_TOO_COMPLEX.
	maxTokenBuf = 256 << 10
	// maxAnchorText is the link text kept to compare with the target.
	maxAnchorText = 512
	// maxStyleDecls is the number of CSS declarations read per element.
	maxStyleDecls = 32
	// ctxEvery is how often (in tokens) the context is checked.
	ctxEvery = 1024
)

// element is one open HTML element.
type element struct {
	name   string
	hidden bool
}

// anchor is the open <a> element whose text is being collected.
type anchor struct {
	host string
	text strings.Builder
}

// htmlWalker holds the state of one HTML part.
type htmlWalker struct {
	s      *state
	stack  []element
	skip   int // depth inside script, style, head or title
	anchor *anchor
}

// voidElements never have an end tag.
var voidElements = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true, "input": true,
	"link": true, "meta": true, "source": true, "track": true, "wbr": true, "param": true,
}

// invisibleElements hold no visible text.
var invisibleElements = map[string]bool{"script": true, "style": true, "head": true, "title": true}

// tagRules map element names to the rule they break.
var tagRules = map[string]Code{
	"script": HTMLScript,
	"form":   HTMLForm, "input": HTMLForm, "textarea": HTMLForm, "select": HTMLForm,
	"iframe": HTMLEmbed, "frame": HTMLEmbed, "frameset": HTMLEmbed, "object": HTMLEmbed,
	"embed": HTMLEmbed, "applet": HTMLEmbed,
}

// html analyzes one decoded HTML part.
func (s *state) html(src []byte) error {
	tokenizer := html.NewTokenizer(bytes.NewReader(src))
	tokenizer.SetMaxBuf(maxTokenBuf)
	walker := &htmlWalker{s: s}
	defer walker.closeAnchor()
	for {
		tt := tokenizer.Next()
		if tt == html.ErrorToken {
			if err := tokenizer.Err(); !errors.Is(err, io.EOF) {
				s.hit(ContentTooComplex)
			}
			return nil
		}
		s.tokens++
		if s.tokens > s.lim.MaxTokens {
			s.hit(ContentTooComplex)
			return nil
		}
		if s.tokens%ctxEvery == 0 {
			if err := s.check(); err != nil {
				return err
			}
		}
		switch tt {
		case html.TextToken:
			walker.text(tokenizer.Text())
		case html.StartTagToken, html.SelfClosingTagToken:
			walker.start(tokenizer, tt == html.SelfClosingTagToken)
		case html.EndTagToken:
			name, _ := tokenizer.TagName()
			walker.end(string(name))
		case html.ErrorToken, html.CommentToken, html.DoctypeToken:
		}
	}
}

func (w *htmlWalker) hidden() bool { return len(w.stack) > 0 && w.stack[len(w.stack)-1].hidden }

func (w *htmlWalker) text(t []byte) {
	if w.skip > 0 {
		return
	}
	str := string(t)
	if hasZeroWidth(str) {
		w.s.hit(ZeroWidthText)
	}
	if !w.hidden() {
		n := visibleLen(str)
		w.s.text += n
		w.s.htmlText += n
	}
	if w.anchor != nil && w.anchor.text.Len() < maxAnchorText {
		w.anchor.text.WriteString(str[:min(len(str), maxAnchorText-w.anchor.text.Len())])
	}
}

// attrs are the attributes of one start tag the rules read.
type attrs struct {
	href, src, action, style, alt, width, height string
	hasAlt, hidden, handler                      bool
}

func readAttrs(tokenizer *html.Tokenizer) attrs {
	var attributes attrs
	for more := true; more; {
		var rawKey, rawValue []byte
		rawKey, rawValue, more = tokenizer.TagAttr()
		switch key := string(rawKey); {
		case key == "href":
			attributes.href = string(rawValue)
		case key == "src":
			attributes.src = string(rawValue)
		case key == "action" || key == "formaction":
			attributes.action = string(rawValue)
		case key == "style":
			attributes.style = string(rawValue)
		case key == "alt":
			attributes.alt, attributes.hasAlt = string(rawValue), true
		case key == "width":
			attributes.width = string(rawValue)
		case key == "height":
			attributes.height = string(rawValue)
		case key == "hidden":
			attributes.hidden = true
		case len(key) > 2 && strings.HasPrefix(key, "on"):
			attributes.handler = true
		}
	}
	return attributes
}

func (w *htmlWalker) start(tokenizer *html.Tokenizer, selfClosing bool) {
	raw, hasAttr := tokenizer.TagName()
	name := string(raw)
	var attributes attrs
	if hasAttr {
		attributes = readAttrs(tokenizer)
	}
	if c, ok := tagRules[name]; ok {
		w.s.hit(c)
	}
	if attributes.handler {
		w.s.hit(HTMLScript)
	}
	style := parseStyle(attributes.style)
	hidden := w.hidden() || attributes.hidden || hiddenStyle(style)
	w.links(name, attributes, hidden)
	if name == "img" {
		w.image(attributes, style)
	}
	if selfClosing || voidElements[name] {
		return
	}
	if len(w.stack) >= w.s.lim.MaxDepth {
		w.s.hit(ContentTooComplex)
		return
	}
	if invisibleElements[name] {
		w.skip++
	}
	w.stack = append(w.stack, element{name: name, hidden: hidden})
}

// links checks the URLs of one element and opens an anchor.
func (w *htmlWalker) links(name string, attributes attrs, hidden bool) {
	w.s.link(attributes.src, name == "img")
	w.s.link(attributes.action, false)
	if attributes.href == "" {
		return
	}
	host := w.s.link(attributes.href, false)
	if hidden && (name == "a" || name == "area") && !strings.HasPrefix(strings.TrimSpace(attributes.href), "#") {
		w.s.hit(HiddenLink)
	}
	if name == "a" {
		w.closeAnchor()
		w.anchor = &anchor{host: host}
	}
}

func (w *htmlWalker) image(attributes attrs, style map[string]string) {
	width, height := cmp.Or(style["width"], attributes.width), cmp.Or(style["height"], attributes.height)
	if tiny(width) && tiny(height) {
		w.s.pixels++
		return
	}
	w.s.images++
	if !attributes.hasAlt {
		w.s.hit(ImageNoAlt)
	}
}

// tiny reports whether a CSS or attribute length is at most one pixel.
func tiny(v string) bool {
	n, ok := length(v)
	return ok && n <= 1
}

// length parses a length such as "0", "1px" or "0.5em".
func length(value string) (float64, bool) {
	value = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(value), "!important"))
	end := 0
	for end < len(value) && (value[end] >= '0' && value[end] <= '9' || value[end] == '.') {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.ParseFloat(value[:end], 64)
	if err != nil {
		return 0, false
	}
	switch unit := strings.TrimSpace(value[end:]); unit {
	case "", "px", "pt", "em", "rem", "%", "vh", "vw":
		return n, true
	}
	return 0, false
}

func (w *htmlWalker) end(name string) {
	if name == "a" {
		w.closeAnchor()
	}
	for i := len(w.stack) - 1; i >= 0; i-- {
		if w.stack[i].name != name {
			continue
		}
		for _, e := range w.stack[i:] {
			if invisibleElements[e.name] {
				w.skip = max(w.skip-1, 0)
			}
		}
		w.stack = w.stack[:i]
		return
	}
}

// closeAnchor compares the text of the open anchor with its target.
func (w *htmlWalker) closeAnchor() {
	a := w.anchor
	w.anchor = nil
	if a == nil || a.host == "" {
		return
	}
	if shown := linkTextDomain(a.text.String()); shown != "" && !sameSite(shown, a.host) {
		w.s.hit(LinkDomainMismatch)
	}
}

// parseStyle reads the declarations of a style attribute (lower-case
// properties and values without spaces).
func parseStyle(style string) map[string]string {
	if style == "" {
		return nil
	}
	out := map[string]string{}
	n := 0
	for decl := range strings.SplitSeq(style, ";") {
		n++
		if n > maxStyleDecls {
			break
		}
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		out[strings.ToLower(strings.TrimSpace(prop))] = strings.ToLower(strings.Join(strings.Fields(val), ""))
	}
	return out
}

// hiddenStyle reports CSS that hides an element from the reader.
func hiddenStyle(style map[string]string) bool {
	val := func(p string) string {
		return strings.TrimSuffix(style[p], "!important")
	}
	if val("display") == "none" || val("visibility") == "hidden" {
		return true
	}
	if n, ok := length(style["font-size"]); ok && n == 0 {
		return true
	}
	if n, ok := length(style["opacity"]); ok && n == 0 {
		return true
	}
	if mh, ok := length(style["max-height"]); ok && mh == 0 && val("overflow") == "hidden" {
		return true
	}
	return false
}
