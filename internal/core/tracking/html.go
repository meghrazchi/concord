package tracking

import (
	"bytes"
	"errors"
	"io"
	"strings"

	"golang.org/x/net/html"
)

// Bounds of the HTML rewrite.
const (
	// MaxHTMLBytes is the largest decoded HTML part that is rewritten. A
	// larger part is sent as it is (Gmail clips HTML above 102 KB anyway,
	// and the rewrite holds a part in memory).
	MaxHTMLBytes = 512 << 10
	// maxTokenBuf bounds one HTML token (a huge text run or tag).
	maxTokenBuf = 256 << 10
)

// NoTrackAttribute on an <a> element keeps its link out of the rewrite.
const NoTrackAttribute = "data-concord-no-track"

// Paths of the tracking URLs below https://links.<domain>.
const (
	// ClickPath is the path prefix of a click URL.
	ClickPath = "/c/"
	// OpenPath is the path prefix of the open pixel URL.
	OpenPath = "/o/"
)

// optOutMarkers in a URL mark an unsubscribe or preference link, which is
// never rewritten: it must reach the recipient's preference page untouched
// and must not be fetched twice by a scanner that follows the redirect.
var optOutMarkers = []string{"unsubscribe", "opt-out", "optout", "opt_out"}

// errMalformedHTML reports HTML the tokenizer could not walk to its end.
var errMalformedHTML = errors.New("tracking: malformed html")

// htmlRewrite walks one decoded HTML part. link is called for the target of
// every eligible anchor and returns its tracking URL, or "" to leave the
// anchor alone; pixel is the open pixel URL to insert (empty: none). It
// returns the new part and whether anything changed. Errors:
// errMalformedHTML when the tokenizer fails before the end of the input; the
// caller keeps the original part.
func htmlRewrite(src []byte, link func(target string) string, pixel string) ([]byte, bool, error) {
	tokenizer := html.NewTokenizer(bytes.NewReader(src))
	tokenizer.SetMaxBuf(maxTokenBuf)
	out := bytes.NewBuffer(make([]byte, 0, len(src)+len(src)/8))
	bodyEnd := -1
	changed := false
	for {
		tt := tokenizer.Next()
		if tt == html.ErrorToken {
			if err := tokenizer.Err(); !errors.Is(err, io.EOF) {
				return nil, false, errMalformedHTML
			}
			break
		}
		raw := append([]byte(nil), tokenizer.Raw()...)
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			if rewritten, ok := rewriteAnchor(tokenizer, tt, link); ok {
				out.Write(rewritten)
				changed = true
				continue
			}
		case html.EndTagToken:
			if name, _ := tokenizer.TagName(); string(name) == "body" {
				bodyEnd = out.Len()
			}
		default:
		}
		out.Write(raw)
	}
	result := out.Bytes()
	if pixel != "" {
		img := []byte(`<img src="` + html.EscapeString(pixel) + `" width="1" height="1" alt="" border="0" style="border:0;width:1px;height:1px">`)
		if bodyEnd < 0 {
			bodyEnd = len(result)
		}
		result = append(result[:bodyEnd:bodyEnd], append(img, result[bodyEnd:]...)...)
		changed = true
	}
	return result, changed, nil
}

// rewriteAnchor returns the start tag of an <a> element whose href was
// replaced by its tracking URL, or false when the tag is not an anchor or
// its link stays as it is.
func rewriteAnchor(tokenizer *html.Tokenizer, tt html.TokenType, link func(string) string) ([]byte, bool) {
	name, hasAttr := tokenizer.TagName()
	if string(name) != "a" || !hasAttr {
		return nil, false
	}
	type attribute struct{ key, value string }
	var attrs []attribute
	hrefAt := -1
	for hasAttr {
		var key, value []byte
		key, value, hasAttr = tokenizer.TagAttr()
		switch k := string(key); k {
		case NoTrackAttribute:
			return nil, false
		case "href":
			if hrefAt < 0 {
				hrefAt = len(attrs)
			}
		}
		attrs = append(attrs, attribute{string(key), string(value)})
	}
	if hrefAt < 0 {
		return nil, false
	}
	tracked := link(strings.TrimSpace(attrs[hrefAt].value))
	if tracked == "" {
		return nil, false
	}
	attrs[hrefAt].value = tracked
	var buf bytes.Buffer
	buf.WriteString("<a")
	for _, a := range attrs {
		buf.WriteByte(' ')
		buf.WriteString(a.key)
		buf.WriteString(`="`)
		buf.WriteString(html.EscapeString(a.value))
		buf.WriteByte('"')
	}
	if tt == html.SelfClosingTagToken {
		buf.WriteString(" /")
	}
	buf.WriteByte('>')
	return buf.Bytes(), true
}

// optOutLink reports whether target looks like an unsubscribe or preference
// link.
func optOutLink(target string) bool {
	lower := strings.ToLower(target)
	for _, marker := range optOutMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
