package message

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// foldWidth is the recommended line length of RFC 5322 §2.1.1.
const foldWidth = 78

// buildMIME assembles an RFC 5322 message with CRLF line endings. Bcc
// recipients never appear in the headers. The structure is
// multipart/alternative (text + HTML) when an HTML body is present, with a
// text part generated from the HTML when the caller sent none; otherwise a
// single text/plain part. Bodies are quoted-printable (lines <= 76).
func buildMIME(c *composed, id model.MessageID, date time.Time) []byte {
	var b bytes.Buffer
	b.Grow(len(c.text) + 2*len(c.html) + 1024)
	writeHeader(&b, "From", (&mail.Address{Name: c.fromName, Address: c.from}).String())
	if to := c.addresses(model.RecipientTo); len(to) > 0 {
		writeHeader(&b, "To", addressList(to))
	}
	if cc := c.addresses(model.RecipientCc); len(cc) > 0 {
		writeHeader(&b, "Cc", addressList(cc))
	}
	writeHeader(&b, "Subject", encodeText(c.subject))
	writeHeader(&b, "Date", date.Format(time.RFC1123Z))
	writeHeader(&b, "Message-ID", "<"+string(id)+"@"+model.EmailDomain(c.from)+">")
	writeHeader(&b, "MIME-Version", "1.0")
	for _, h := range c.headers {
		v := h.Value
		if strings.HasPrefix(strings.ToLower(h.Name), "x-") {
			v = encodeText(v)
		}
		writeHeader(&b, h.Name, v)
	}
	text := c.text
	if text == "" {
		text = htmlToText(c.html)
	}
	if c.html == "" {
		writePart(&b, "text/plain; charset=utf-8", text)
		return b.Bytes()
	}
	boundary := boundaryFor(id)
	writeHeader(&b, "Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
	b.WriteString("\r\n")
	b.WriteString("--" + boundary + "\r\n")
	writePart(&b, "text/plain; charset=utf-8", text)
	b.WriteString("\r\n--" + boundary + "\r\n")
	writePart(&b, "text/html; charset=utf-8", c.html)
	b.WriteString("\r\n--" + boundary + "--\r\n")
	return b.Bytes()
}

// boundaryFor derives a boundary from the message ID: deterministic (golden
// tests) and unguessable by the sender before the ID is assigned.
func boundaryFor(id model.MessageID) string {
	sum := sha256.Sum256([]byte("concord-boundary|" + string(id)))
	return "=_concord_" + hex.EncodeToString(sum[:12])
}

func addressList(addrs []string) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = (&mail.Address{Address: a}).String()
	}
	return strings.Join(parts, ", ")
}

// encodeText returns s unchanged when it is printable ASCII and as RFC 2047
// encoded-words otherwise.
func encodeText(s string) string {
	if printableASCII(s) {
		return s
	}
	return mime.QEncoding.Encode("utf-8", s)
}

// writePart writes Content-Type and Content-Transfer-Encoding, a blank line
// and the quoted-printable body ending with CRLF.
func writePart(b *bytes.Buffer, contentType, body string) {
	writeHeader(b, "Content-Type", contentType)
	writeHeader(b, "Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(b)
	// Writes to a bytes.Buffer never fail; the checks only satisfy the
	// io.Writer contract.
	if _, err := qp.Write([]byte(body)); err != nil {
		return
	}
	if err := qp.Close(); err != nil {
		return
	}
	if !bytes.HasSuffix(b.Bytes(), []byte("\r\n")) {
		b.WriteString("\r\n")
	}
}

// writeHeader writes "Name: value" folded at whitespace so that lines stay
// within 78 characters where possible (RFC 5322 §2.2.3). Values never contain
// CR or LF (validated), so folding cannot inject a header.
func writeHeader(b *bytes.Buffer, name, value string) {
	line := name + ":"
	width := len(line)
	b.WriteString(line)
	for i, word := range strings.Split(value, " ") {
		sep := " "
		if width+1+len(word) > foldWidth && (i > 0 || len(word) < foldWidth) {
			b.WriteString("\r\n")
			width = 0
		}
		b.WriteString(sep)
		b.WriteString(word)
		width += len(sep) + len(word)
	}
	b.WriteString("\r\n")
}
