package tracking

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/textproto"
	"strings"
)

// Bounds of the MIME walk.
const (
	// maxMIMEDepth is the deepest multipart nesting that is searched for
	// HTML.
	maxMIMEDepth = 8
	// maxLineBytes is the longest line left in a part that is not
	// quoted-printable or base64 encoded (RFC 5322 allows 998 octets); a
	// rewrite that exceeds it re-encodes the part as quoted-printable.
	maxLineBytes = 990
	// base64LineBytes is the line length of re-encoded base64.
	base64LineBytes = 76
)

// htmlCharsets are the charsets whose HTML is byte-compatible with ASCII for
// the characters of a tag, so the tokenizer can walk it. UTF-16, UTF-32 and
// the stateful ISO-2022 encodings are left alone.
var htmlCharsets = []string{"utf-8", "us-ascii", "iso-8859-", "windows-125"}

// walk is the state of the rewrite of one message.
type walk struct {
	// link turns the target of an anchor into its tracking URL ("" leaves it).
	link func(target string) string
	// pixel is the open pixel URL, cleared once a part carries it.
	pixel string
	// htmlParts counts the HTML parts seen; malformed counts the ones the
	// tokenizer failed on; skipped counts those left alone for size or
	// charset.
	htmlParts, malformed, skipped int
	// changed reports that at least one part was rewritten.
	changed bool
}

// splitEntity cuts an entity (a message or a MIME part) into its header
// block, the line break that ends it and the body. ok is false when it has
// no blank line.
func splitEntity(entity []byte) (head []byte, sep string, body []byte, ok bool) {
	crlf := bytes.Index(entity, []byte("\r\n\r\n"))
	lf := bytes.Index(entity, []byte("\n\n"))
	switch {
	case bytes.HasPrefix(entity, []byte("\r\n")):
		return nil, "\r\n", entity[2:], true
	case bytes.HasPrefix(entity, []byte("\n")):
		return nil, "\n", entity[1:], true
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return entity[:crlf], "\r\n\r\n", entity[crlf+4:], true
	case lf >= 0:
		return entity[:lf], "\n\n", entity[lf+2:], true
	default:
		return nil, "", nil, false
	}
}

// parseHeaders reads a header block; ok is false for a block the standard
// parser refuses.
func parseHeaders(head []byte) (textproto.MIMEHeader, bool) {
	block := append(append([]byte(nil), head...), "\r\n\r\n"...)
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(block))).ReadMIMEHeader()
	if err != nil && len(header) == 0 {
		return nil, false
	}
	return header, true
}

// entity rewrites the HTML parts of one entity and returns it.
func (w *walk) entity(entity []byte, depth int) []byte {
	head, sep, body, ok := splitEntity(entity)
	if !ok || depth > maxMIMEDepth {
		return entity
	}
	header, ok := parseHeaders(head)
	if !ok {
		return entity
	}
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		return entity
	}
	switch {
	case strings.HasPrefix(mediaType, "multipart/") && params["boundary"] != "":
		inner := mapMultipart(body, params["boundary"], func(part []byte) []byte { return w.entity(part, depth+1) })
		return join(head, sep, inner)
	case mediaType == "text/html":
		return w.htmlPart(head, sep, body, header, params["charset"])
	default:
		return entity
	}
}

func join(head []byte, sep string, body []byte) []byte {
	out := make([]byte, 0, len(head)+len(sep)+len(body))
	out = append(out, head...)
	out = append(out, sep...)
	return append(out, body...)
}

// htmlPart rewrites one text/html part, keeping its transfer encoding (or
// switching to quoted-printable when a rewritten line would be too long for
// an unencoded part).
func (w *walk) htmlPart(head []byte, sep string, body []byte, header textproto.MIMEHeader, charset string) []byte {
	original := join(head, sep, body)
	w.htmlParts++
	if !htmlCharset(charset) {
		w.skipped++
		return original
	}
	encoding := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	trailing := trailingBreak(body)
	core := body[:len(body)-len(trailing)]
	decoded, ok := decodeBody(core, encoding)
	if !ok {
		w.malformed++
		return original
	}
	if len(decoded) > MaxHTMLBytes {
		w.skipped++
		return original
	}
	pixel := w.pixel
	rewritten, changed, err := htmlRewrite(decoded, w.link, pixel)
	switch {
	case err != nil:
		w.malformed++
		return original
	case !changed:
		return original
	}
	w.pixel = ""
	w.changed = true
	encoded := encodeBody(rewritten, encoding, sep)
	if encoded == nil {
		encoded = encodeBody(rewritten, "quoted-printable", sep)
		head = setHeader(head, "Content-Transfer-Encoding", "quoted-printable", sep)
	}
	return join(head, sep, append(encoded, trailing...))
}

func htmlCharset(charset string) bool {
	charset = strings.ToLower(charset)
	if charset == "" {
		return true
	}
	for _, allowed := range htmlCharsets {
		if strings.HasPrefix(charset, allowed) {
			return true
		}
	}
	return false
}

// trailingBreak returns the line breaks and spaces that end b.
func trailingBreak(b []byte) []byte {
	end := len(b)
	for end > 0 && (b[end-1] == '\n' || b[end-1] == '\r') {
		end--
	}
	return b[end:]
}

// decodeBody undoes the content transfer encoding of a part body.
func decodeBody(body []byte, encoding string) ([]byte, bool) {
	switch encoding {
	case "", "7bit", "8bit", "binary":
		return body, true
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, body)
		decoded, err := base64.StdEncoding.DecodeString(string(clean))
		return decoded, err == nil
	case "quoted-printable":
		decoded, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
		return decoded, err == nil
	default:
		return nil, false
	}
}

// encodeBody applies a content transfer encoding. It returns nil for an
// unencoded part with a line that is too long for one.
func encodeBody(decoded []byte, encoding, sep string) []byte {
	lineBreak := "\r\n"
	if strings.HasPrefix(sep, "\n") {
		lineBreak = "\n"
	}
	switch encoding {
	case "base64":
		text := base64.StdEncoding.EncodeToString(decoded)
		var b strings.Builder
		for len(text) > base64LineBytes {
			b.WriteString(text[:base64LineBytes])
			b.WriteString(lineBreak)
			text = text[base64LineBytes:]
		}
		b.WriteString(text)
		return []byte(b.String())
	case "quoted-printable":
		var b bytes.Buffer
		w := quotedprintable.NewWriter(&b)
		if _, err := w.Write(decoded); err != nil || w.Close() != nil {
			return nil
		}
		return b.Bytes()
	default:
		for line := range bytes.SplitSeq(decoded, []byte("\n")) {
			if len(line) > maxLineBytes {
				return nil
			}
		}
		return decoded
	}
}

// setHeader replaces (or adds) one header field of a header block.
func setHeader(head []byte, name, value, sep string) []byte {
	lineBreak := "\r\n"
	if strings.HasPrefix(sep, "\n") {
		lineBreak = "\n"
	}
	var kept []string
	dropping := false
	for _, line := range strings.SplitAfter(string(head), "\n") {
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case trimmed == "":
		case dropping && (trimmed[0] == ' ' || trimmed[0] == '\t'):
		case strings.EqualFold(strings.TrimSpace(strings.SplitN(trimmed, ":", 2)[0]), name) && strings.Contains(trimmed, ":"):
			dropping = true
		default:
			dropping = false
			kept = append(kept, trimmed)
		}
	}
	kept = append(kept, name+": "+value)
	return []byte(strings.Join(kept, lineBreak))
}

// mapMultipart applies apply to every part of a multipart body and returns the
// body with the parts replaced; the preamble, the delimiter lines and the
// epilogue are kept byte for byte. The line break before a delimiter belongs
// to the delimiter, not to the part. A body without delimiters is returned
// as it is.
func mapMultipart(body []byte, boundary string, apply func(part []byte) []byte) []byte {
	open, closing := "--"+boundary, "--"+boundary+"--"
	var out bytes.Buffer
	out.Grow(len(body) + len(body)/8)
	inPart := false
	regionStart := 0
	for pos := 0; pos < len(body); {
		lineEnd := len(body)
		if i := bytes.IndexByte(body[pos:], '\n'); i >= 0 {
			lineEnd = pos + i + 1
		}
		line := strings.TrimRight(string(body[pos:lineEnd]), " \t\r\n")
		if line != open && line != closing {
			pos = lineEnd
			continue
		}
		region := body[regionStart:pos]
		if inPart {
			lineBreak := trailingLineBreak(region)
			out.Write(apply(region[:len(region)-len(lineBreak)]))
			out.Write(lineBreak)
		} else {
			out.Write(region)
		}
		out.Write(body[pos:lineEnd])
		if line == closing {
			out.Write(body[lineEnd:])
			return out.Bytes()
		}
		inPart, regionStart, pos = true, lineEnd, lineEnd
	}
	if inPart {
		out.Write(apply(body[regionStart:]))
	} else {
		out.Write(body[regionStart:])
	}
	return out.Bytes()
}

// trailingLineBreak returns the one line break (CRLF or LF) that ends b.
func trailingLineBreak(b []byte) []byte {
	switch {
	case bytes.HasSuffix(b, []byte("\r\n")):
		return b[len(b)-2:]
	case bytes.HasSuffix(b, []byte("\n")):
		return b[len(b)-1:]
	default:
		return nil
	}
}
