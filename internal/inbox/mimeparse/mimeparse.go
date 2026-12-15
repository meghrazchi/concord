// Package mimeparse turns an inbound RFC 5322 message into the parts an
// inbound route posts (docs/INBOX.md §5): selected headers, the text and
// HTML bodies, and attachments. The input is hostile: every structure is
// bounded (nesting depth, part count, header bytes, decoded bytes per part
// and in total), and a message that breaks a bound or does not parse is
// returned as far as it was read with Partial or Malformed set, never as a
// panic or an unbounded allocation.
package mimeparse

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"path"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/transform"
)

// Limits bound one parse. Zero fields take the DefaultLimits value.
type Limits struct {
	// MaxDepth bounds multipart nesting.
	MaxDepth int
	// MaxParts bounds the parts visited.
	MaxParts int
	// MaxHeaderBytes bounds one header block.
	MaxHeaderBytes int
	// MaxPartBytes bounds one decoded part.
	MaxPartBytes int64
	// MaxTotalBytes bounds the decoded bytes of every part together.
	MaxTotalBytes int64
	// MaxTextBytes bounds Text and HTML each.
	MaxTextBytes int
	// MaxAttachments bounds the attachments returned.
	MaxAttachments int
}

// DefaultLimits are the limits of inbound route parsing.
var DefaultLimits = Limits{
	MaxDepth: 10, MaxParts: 100, MaxHeaderBytes: 64 << 10, MaxPartBytes: 25 << 20,
	MaxTotalBytes: 50 << 20, MaxTextBytes: 1 << 20, MaxAttachments: 50,
}

func (l Limits) withDefaults() Limits {
	defaults := DefaultLimits
	if l.MaxDepth > 0 {
		defaults.MaxDepth = l.MaxDepth
	}
	if l.MaxParts > 0 {
		defaults.MaxParts = l.MaxParts
	}
	if l.MaxHeaderBytes > 0 {
		defaults.MaxHeaderBytes = l.MaxHeaderBytes
	}
	if l.MaxPartBytes > 0 {
		defaults.MaxPartBytes = l.MaxPartBytes
	}
	if l.MaxTotalBytes > 0 {
		defaults.MaxTotalBytes = l.MaxTotalBytes
	}
	if l.MaxTextBytes > 0 {
		defaults.MaxTextBytes = l.MaxTextBytes
	}
	if l.MaxAttachments > 0 {
		defaults.MaxAttachments = l.MaxAttachments
	}
	return defaults
}

// maxHeaderValue bounds one decoded header value kept in Headers.
const maxHeaderValue = 4096

// maxFilename bounds an attachment file name.
const maxFilename = 255

// KeptHeaders are the headers copied to Message.Headers (canonical form).
var KeptHeaders = []string{
	"From", "To", "Cc", "Reply-To", "Subject", "Date", "Message-Id", "In-Reply-To", "References",
	"Authentication-Results",
}

// Attachment is one non-body part.
type Attachment struct {
	// Filename is the sanitized file name ("" when none was given).
	Filename string
	// ContentType is the media type, lower case, without parameters.
	ContentType string
	// ContentID is the Content-ID without angle brackets.
	ContentID string
	// Inline reports Content-Disposition: inline.
	Inline bool
	// Size is the decoded size.
	Size int64
	// SHA256 is the hex digest of the decoded content.
	SHA256 string
	// Data is the decoded content (at most Limits.MaxPartBytes).
	Data []byte
}

// Message is a parsed message.
type Message struct {
	// Headers are the KeptHeaders present, decoded (RFC 2047), first
	// occurrence only, each at most 4096 bytes.
	Headers map[string]string
	// Text is the first text/plain body part, decoded to UTF-8.
	Text string
	// HTML is the first text/html body part, decoded to UTF-8 (not
	// sanitized: see SanitizeHTML).
	HTML string
	// Attachments are the other leaf parts, in order.
	Attachments []Attachment
	// Partial reports that a limit stopped the parse; what was read is
	// returned.
	Partial bool
	// Malformed reports that the structure could not be parsed; what was
	// read before is returned.
	Malformed bool
}

// Header returns a kept header ("" when absent).
func (m *Message) Header(name string) string {
	return m.Headers[textproto.CanonicalMIMEHeaderKey(name)]
}

var errLimit = errors.New("mimeparse: limit reached")

type parser struct {
	lim   Limits
	parts int
	total int64
	msg   *Message
}

// Parse parses raw. It never fails: problems are reported through
// Message.Partial and Message.Malformed.
func Parse(raw []byte, lim Limits) *Message {
	mimeParser := &parser{lim: lim.withDefaults(), msg: &Message{Headers: map[string]string{}}}
	hdr, body, err := mimeParser.readHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		mimeParser.fail(err)
		return mimeParser.msg
	}
	for _, name := range KeptHeaders {
		if v := hdr.Get(name); v != "" {
			mimeParser.msg.Headers[name] = clip(decodeWords(v), maxHeaderValue)
		}
	}
	if err := mimeParser.entity(hdr, body, 0); err != nil {
		mimeParser.fail(err)
	}
	return mimeParser.msg
}

func (p *parser) fail(err error) {
	if errors.Is(err, errLimit) {
		p.msg.Partial = true
		return
	}
	p.msg.Malformed = true
}

// readHeader reads one header block of at most MaxHeaderBytes.
func (p *parser) readHeader(reader *bufio.Reader) (textproto.MIMEHeader, io.Reader, error) {
	limited := &limitedReader{r: reader, n: int64(p.lim.MaxHeaderBytes)}
	headerReader := textproto.NewReader(bufio.NewReader(limited))
	hdr, err := headerReader.ReadMIMEHeader()
	if err != nil {
		if limited.hit {
			return nil, nil, errLimit
		}
		if !errors.Is(err, io.EOF) || hdr == nil {
			return nil, nil, fmt.Errorf("read header: %w", err)
		}
	}
	// The textproto reader buffered past the header; continue from it.
	return hdr, io.MultiReader(headerReader.R, reader), nil
}

// limitedReader is io.LimitReader that records that the limit was hit.
type limitedReader struct {
	r   io.Reader
	n   int64
	hit bool
}

func (l *limitedReader) Read(b []byte) (int, error) {
	if l.n <= 0 {
		l.hit = true
		return 0, io.EOF
	}
	if int64(len(b)) > l.n {
		b = b[:l.n]
	}
	n, err := l.r.Read(b)
	l.n -= int64(n)
	return n, err //nolint:wrapcheck // a reader passes errors through
}

// entity handles one entity (the message or a part) with its header.
func (p *parser) entity(hdr textproto.MIMEHeader, body io.Reader, depth int) error {
	p.parts++
	if p.parts > p.lim.MaxParts {
		return errLimit
	}
	ctype, params, err := mime.ParseMediaType(hdr.Get("Content-Type"))
	if err != nil || ctype == "" {
		ctype, params = "text/plain", map[string]string{}
	}
	if strings.HasPrefix(ctype, "multipart/") {
		return p.multipart(params["boundary"], body, depth)
	}
	return p.leaf(hdr, ctype, params, body)
}

// multipart walks the parts of a multipart entity.
func (p *parser) multipart(boundary string, body io.Reader, depth int) error {
	if depth >= p.lim.MaxDepth {
		return errLimit
	}
	if boundary == "" || len(boundary) > 70 {
		return errors.New("mimeparse: multipart without a valid boundary")
	}
	mr := multipart.NewReader(body, boundary)
	for {
		part, err := mr.NextRawPart()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err //nolint:wrapcheck // classified by fail
		}
		if len(headerBytes(part.Header)) > p.lim.MaxHeaderBytes {
			return errLimit
		}
		if err := p.entity(part.Header, part, depth+1); err != nil {
			return err
		}
	}
}

// headerBytes approximates the size of a part header.
func headerBytes(h textproto.MIMEHeader) []byte {
	var b bytes.Buffer
	for k, vs := range h {
		for _, v := range vs {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	return b.Bytes()
}

// leaf decodes a non-multipart part into the body or an attachment.
func (p *parser) leaf(hdr textproto.MIMEHeader, ctype string, params map[string]string, body io.Reader) error {
	data, err := p.decode(hdr.Get("Content-Transfer-Encoding"), body)
	if err != nil && !errors.Is(err, errLimit) {
		return err
	}
	// A malformed Content-Disposition yields "" (or the bare type when only
	// its parameters are bad) and no parameters: the part has no name.
	disp, dparams, perr := mime.ParseMediaType(hdr.Get("Content-Disposition"))
	if perr != nil {
		dparams = nil
	}
	filename := dparams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	isBody := disp != "attachment" && filename == ""
	switch {
	case isBody && ctype == "text/plain" && p.msg.Text == "":
		p.msg.Text = p.text(data, params["charset"])
	case isBody && ctype == "text/html" && p.msg.HTML == "":
		p.msg.HTML = p.text(data, params["charset"])
	default:
		if len(p.msg.Attachments) >= p.lim.MaxAttachments {
			return errLimit
		}
		sum := sha256.Sum256(data)
		p.msg.Attachments = append(p.msg.Attachments, Attachment{
			Filename: SanitizeFilename(decodeWords(filename)), ContentType: ctype,
			ContentID: clip(strings.Trim(strings.TrimSpace(hdr.Get("Content-Id")), "<>"), 256),
			Inline:    disp == "inline", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), Data: data,
		})
	}
	return err
}

// decode reads and transfer-decodes a part within the part and total
// limits; on a limit it returns what fit and errLimit.
func (p *parser) decode(cte string, body io.Reader) ([]byte, error) {
	var decoder io.Reader
	switch strings.ToLower(strings.TrimSpace(cte)) {
	case "base64":
		decoder = base64.NewDecoder(base64.StdEncoding, &base64Cleaner{r: body})
	case "quoted-printable":
		decoder = quotedprintable.NewReader(body)
	default:
		decoder = body
	}
	room := min(p.lim.MaxPartBytes, p.lim.MaxTotalBytes-p.total)
	if room < 0 {
		room = 0
	}
	data, err := io.ReadAll(io.LimitReader(decoder, room+1))
	if int64(len(data)) > room {
		data = data[:room]
		p.total += int64(len(data))
		return data, errLimit
	}
	p.total += int64(len(data))
	if err != nil {
		// A broken encoding keeps what decoded so far.
		p.msg.Malformed = true
	}
	return data, nil
}

// base64Cleaner drops the characters base64 bodies carry besides the
// alphabet (line breaks, spaces), so the stdlib decoder accepts them.
type base64Cleaner struct{ r io.Reader }

func (c *base64Cleaner) Read(b []byte) (int, error) {
	for {
		n, err := c.r.Read(b)
		j := 0
		for _, ch := range b[:n] {
			if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '+' || ch == '/' || ch == '=' {
				b[j] = ch
				j++
			}
		}
		if j > 0 || err != nil {
			return j, err //nolint:wrapcheck // a reader passes errors through
		}
	}
}

// text decodes data from charset to UTF-8 (invalid bytes replaced) and
// bounds it.
func (p *parser) text(data []byte, charset string) string {
	s := toUTF8(data, charset)
	return clip(s, p.lim.MaxTextBytes)
}

func toUTF8(data []byte, charset string) string {
	cs := strings.ToLower(strings.TrimSpace(charset))
	if cs != "" && cs != "utf-8" && cs != "us-ascii" {
		if enc, err := htmlindex.Get(cs); err == nil {
			if out, _, err := transform.Bytes(enc.NewDecoder(), data); err == nil {
				data = out
			}
		}
	}
	return strings.ToValidUTF8(string(data), "�")
}

var wordDecoder = &mime.WordDecoder{CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
	enc, err := htmlindex.Get(strings.ToLower(charset))
	if err != nil {
		return nil, err //nolint:wrapcheck // the decoder keeps the word undecoded
	}
	return transform.NewReader(input, enc.NewDecoder()), nil
}}

// decodeWords decodes RFC 2047 encoded words; undecodable text is kept.
func decodeWords(s string) string {
	if out, err := wordDecoder.DecodeHeader(s); err == nil {
		s = out
	}
	return strings.ToValidUTF8(s, "�")
}

// clip bounds s to n bytes without splitting a UTF-8 sequence.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// A rune is at most utf8.UTFMax bytes: step back over at most that many
	// continuation bytes, so a run of stray bytes (invalid UTF-8) cannot
	// shrink the result far below n.
	for back := 0; back < utf8.UTFMax-1 && n > 0 && !utf8.RuneStart(s[n]); back++ {
		n--
	}
	return s[:n]
}

// SanitizeFilename reduces a sender-supplied file name to its base name
// without path separators, control characters or a leading dot, at most
// 255 bytes. Empty or unusable names become "".
func SanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == ':' || r == '"' || r == '<' || r == '>' || r == '|' || r == '?' || r == '*' || r == utf8.RuneError {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimLeft(strings.TrimSpace(b.String()), ".")
	return clip(out, maxFilename)
}

// AddressList parses an address header into bare addresses (invalid
// entries are skipped; at most max entries).
func AddressList(v string, maxEntries int) []string {
	list, err := mail.ParseAddressList(v)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, min(len(list), maxEntries))
	for _, a := range list {
		if len(out) == maxEntries {
			break
		}
		out = append(out, a.Address)
	}
	return out
}
