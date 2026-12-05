package smtpd

import (
	"bytes"
	"testing"
)

// hasBareLineEnding is the reference definition: a CR not followed by LF, or
// an LF not preceded by CR.
func hasBareLineEnding(b []byte) bool {
	for i, c := range b {
		switch {
		case c == '\r' && (i+1 >= len(b) || b[i+1] != '\n'):
			return true
		case c == '\n' && (i == 0 || b[i-1] != '\r'):
			return true
		}
	}
	return false
}

// FuzzLineChecker checks the streaming smuggling scanner against the
// reference definition for every split of the input into two pieces.
func FuzzLineChecker(f *testing.F) {
	for _, s := range []string{
		"", "a\r\nb\r\n", "\n.\r\n", "\r\n.\n", "\r.\r", "\n.\n", "a\r", "\r\r\n", ".\r\n", "x\r\n.\r\nMAIL FROM:<a@b>\r\n",
		"\r\n.\r\r\n.\r\n",
	} {
		f.Add([]byte(s), uint8(0))
	}
	f.Fuzz(func(t *testing.T, data []byte, split uint8) {
		cut := int(split) % (len(data) + 1)
		var lc lineChecker
		err := lc.check(data[:cut])
		if err == nil {
			err = lc.check(data[cut:])
		}
		if err == nil {
			err = lc.finish()
		}
		if want := hasBareLineEnding(data); (err != nil) != want {
			t.Fatalf("check(%q) error=%v, want bare line ending=%v", data, err, want)
		}
	})
}

// FuzzParseControls checks that control header parsing never panics and only
// returns values that are safe to forward.
func FuzzParseControls(f *testing.F) {
	for _, s := range []string{
		"Subject: x\r\n\r\nbody",
		"X-Concord-Stream: marketing\r\nX-Concord-Idempotency-Key: k-1\r\n\r\n",
		"Message-ID: <a@b>\r\n\r\n",
		"X-Concord-Stream:\r\n transactional\r\n\r\n",
		"\r\nbody",
		" folded\r\n",
		"X-Concord-Idempotency-Key: a b\r\n\r\n",
		"X-Concord-Stream: marketing\r\nX-Concord-Stream: transactional\r\n\r\n",
	} {
		f.Add([]byte(s), true)
	}
	f.Fuzz(func(t *testing.T, head []byte, complete bool) {
		c, err := parseControls(head, complete)
		if err != nil {
			return
		}
		hdr := head
		if i := bytes.Index(head, []byte("\r\n\r\n")); i >= 0 {
			hdr = head[:i+2]
		}
		if bytes.Count(bytes.ToLower(append([]byte("\r\n"), hdr...)), []byte("\r\nx-concord-stream:")) > 1 && c.stream != 0 {
			t.Fatalf("a repeated stream header was accepted in %q", head)
		}
		if c.idempotencyKey != "" && !validControlValue(c.idempotencyKey) {
			t.Fatalf("unsafe idempotency key %q", c.idempotencyKey)
		}
		if !complete && !bytes.HasPrefix(head, []byte("\r\n")) && !bytes.Contains(head, []byte("\r\n\r\n")) {
			t.Fatalf("accepted an unterminated header section %q", head)
		}
	})
}
