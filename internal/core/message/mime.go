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
func buildMIME(draft *composed, id model.MessageID, date time.Time) []byte {
	var buffer bytes.Buffer
	buffer.Grow(len(draft.text) + 2*len(draft.html) + 1024)
	writeHeader(&buffer, "From", (&mail.Address{Name: draft.fromName, Address: draft.from}).String())
	if to := draft.addresses(model.RecipientTo); len(to) > 0 {
		writeHeader(&buffer, "To", addressList(to))
	}
	if cc := draft.addresses(model.RecipientCc); len(cc) > 0 {
		writeHeader(&buffer, "Cc", addressList(cc))
	}
	writeHeader(&buffer, "Subject", encodeText(draft.subject))
	writeHeader(&buffer, "Date", date.Format(time.RFC1123Z))
	writeHeader(&buffer, "Message-ID", "<"+string(id)+"@"+model.EmailDomain(draft.from)+">")
	writeHeader(&buffer, "MIME-Version", "1.0")
	for _, h := range draft.headers {
		v := h.Value
		if strings.HasPrefix(strings.ToLower(h.Name), "x-") {
			v = encodeText(v)
		}
		writeHeader(&buffer, h.Name, v)
	}
	text := draft.text
	if text == "" {
		text = htmlToText(draft.html)
	}
	if draft.html == "" {
		writePart(&buffer, "text/plain; charset=utf-8", text)
		return buffer.Bytes()
	}
	boundary := boundaryFor(id)
	writeHeader(&buffer, "Content-Type", `multipart/alternative; boundary="`+boundary+`"`)
	buffer.WriteString("\r\n")
	buffer.WriteString("--" + boundary + "\r\n")
	writePart(&buffer, "text/plain; charset=utf-8", text)
	buffer.WriteString("\r\n--" + boundary + "\r\n")
	writePart(&buffer, "text/html; charset=utf-8", draft.html)
	buffer.WriteString("\r\n--" + boundary + "--\r\n")
	return buffer.Bytes()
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

// maxEncodedWord is the longest RFC 2047 encoded-word (§2).
const maxEncodedWord = 75

// encodeText returns s unchanged when it is printable ASCII that can be
// folded at spaces, and as RFC 2047 encoded-words otherwise. A word too long
// to fold (up to 998 octets without a space) is encoded too, because
// encoded-words can be split, so no header line exceeds the 998-octet limit
// of RFC 5322 §2.1.1.
func encodeText(s string) string {
	if !printableASCII(s) {
		return mime.QEncoding.Encode("utf-8", s)
	}
	for word := range strings.SplitSeq(s, " ") {
		if len(word) > maxEncodedWord {
			return qEncodeASCII(s)
		}
	}
	return s
}

// qEncodeASCII encodes printable ASCII as "Q" encoded-words of at most
// maxEncodedWord characters separated by spaces (mime.QEncoding leaves
// printable ASCII as it is).
func qEncodeASCII(text string) string {
	const prefix, suffix = "=?utf-8?q?", "?="
	limit := maxEncodedWord - len(prefix) - len(suffix)
	var out, word strings.Builder
	flush := func() {
		if word.Len() == 0 {
			return
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteString(prefix + word.String() + suffix)
		word.Reset()
	}
	for i := range len(text) {
		c := text[i]
		tok := string(c)
		switch {
		case c == ' ':
			tok = "_"
		case c == '=' || c == '?' || c == '_' || !isQSafe(c):
			tok = "=" + strings.ToUpper(hex.EncodeToString([]byte{c}))
		}
		if word.Len()+len(tok) > limit {
			flush()
		}
		word.WriteString(tok)
	}
	flush()
	return out.String()
}

// isQSafe reports whether c may appear literally in a "Q" encoded-word of a
// header (RFC 2047 §5 rule 3).
func isQSafe(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '!' || c == '*' || c == '+' || c == '-' || c == '/'
}

// writePart writes Content-Type and Content-Transfer-Encoding, a blank line
// and the quoted-printable body ending with CRLF.
func writePart(buffer *bytes.Buffer, contentType, body string) {
	writeHeader(buffer, "Content-Type", contentType)
	writeHeader(buffer, "Content-Transfer-Encoding", "quoted-printable")
	buffer.WriteString("\r\n")
	qp := quotedprintable.NewWriter(buffer)
	// Writes to a bytes.Buffer never fail; the checks only satisfy the
	// io.Writer contract.
	if _, err := qp.Write([]byte(body)); err != nil {
		return
	}
	if err := qp.Close(); err != nil {
		return
	}
	if !bytes.HasSuffix(buffer.Bytes(), []byte("\r\n")) {
		buffer.WriteString("\r\n")
	}
}

// writeHeader writes "Name: value" folded at whitespace so that lines stay
// within 78 characters where possible (RFC 5322 §2.2.3). Values never contain
// CR or LF (validated), so folding cannot inject a header.
func writeHeader(buffer *bytes.Buffer, name, value string) {
	line := name + ":"
	width := len(line)
	buffer.WriteString(line)
	for i, word := range strings.Split(value, " ") {
		sep := " "
		if width+1+len(word) > foldWidth && (i > 0 || len(word) < foldWidth) {
			buffer.WriteString("\r\n")
			width = 0
		}
		buffer.WriteString(sep)
		buffer.WriteString(word)
		width += len(sep) + len(word)
	}
	buffer.WriteString("\r\n")
}
