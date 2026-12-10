// Package mbox writes messages in the mboxrd format (RFC 4155 with the
// reversible "From " quoting), the file format of a mailbox export
// (docs/COMPLIANCE.md section 2).
//
// A file is a sequence of messages, each introduced by a "From " line and
// followed by a blank line. Inside a message every line that starts with
// zero or more ">" and then "From " gets one more ">", so a reader can tell
// a message boundary from message text and undo the quoting exactly. Line
// endings are written as LF, the convention of mbox files.
package mbox

import (
	"bytes"
	"fmt"
	"io"
	"time"
)

// separatorTimeLayout is the asctime layout of the "From " line.
const separatorTimeLayout = "Mon Jan _2 15:04:05 2006"

// separatorSender is the placeholder sender of the "From " line. The real
// sender is in the message's own headers; using a constant keeps the line
// free of anything copied from the message.
const separatorSender = "MAILER-DAEMON"

// Write appends one message to w, received at the given time, and returns
// the number of bytes written.
func Write(w io.Writer, receivedAt time.Time, raw []byte) (int64, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "From %s %s\n", separatorSender, receivedAt.UTC().Format(separatorTimeLayout))
	out.Write(Quote(raw))
	out.WriteByte('\n')
	written, err := w.Write(out.Bytes())
	if err != nil {
		return int64(written), fmt.Errorf("mbox: write: %w", err)
	}
	return int64(written), nil
}

// Quote turns a message into the lines stored in an mbox file: CRLF becomes
// LF, the message ends with a line feed, and every "From " line (with any
// number of ">" before it) gets one more ">".
func Quote(raw []byte) []byte {
	text := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if len(text) == 0 || text[len(text)-1] != '\n' {
		text = append(text, '\n')
	}
	var out bytes.Buffer
	out.Grow(len(text) + 16)
	for len(text) > 0 {
		line, rest, _ := bytes.Cut(text, []byte("\n"))
		if isFromLine(line) {
			out.WriteByte('>')
		}
		out.Write(line)
		out.WriteByte('\n')
		text = rest
	}
	return out.Bytes()
}

// Unquote reverses the quoting of Quote: it removes one ">" from every line
// that is "From " with one or more ">" before it. It is the reader's half,
// used to prove that nothing is lost.
func Unquote(quoted []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(quoted))
	for len(quoted) > 0 {
		line, rest, _ := bytes.Cut(quoted, []byte("\n"))
		if len(line) > 0 && line[0] == '>' && isFromLine(line) {
			line = line[1:]
		}
		out.Write(line)
		out.WriteByte('\n')
		quoted = rest
	}
	return out.Bytes()
}

// isFromLine reports whether line is "From " after any number of ">".
func isFromLine(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(line, ">"), []byte("From "))
}
