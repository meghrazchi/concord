package smtpd

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/pires/go-proxyproto"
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
		parsed, err := parseControls(head, complete)
		if err != nil {
			return
		}
		hdr := head
		if i := bytes.Index(head, []byte("\r\n\r\n")); i >= 0 {
			hdr = head[:i+2]
		}
		if bytes.Count(bytes.ToLower(append([]byte("\r\n"), hdr...)), []byte("\r\nx-concord-stream:")) > 1 && parsed.stream != 0 {
			t.Fatalf("a repeated stream header was accepted in %q", head)
		}
		if parsed.idempotencyKey != "" && !validControlValue(parsed.idempotencyKey) {
			t.Fatalf("unsafe idempotency key %q", parsed.idempotencyKey)
		}
		if !complete && !bytes.HasPrefix(head, []byte("\r\n")) && !bytes.Contains(head, []byte("\r\n\r\n")) {
			t.Fatalf("accepted an unterminated header section %q", head)
		}
	})
}

// FuzzProxyHeader checks the PROXY header path against its contract: it
// never panics, only a v1 or v2 signature is ever accepted, an accepted
// header yields the socket address or a usable TCP client address, and the
// bytes after the header reach the SMTP server unchanged.
func FuzzProxyHeader(f *testing.F) {
	for _, header := range []string{
		"PROXY TCP4 192.0.2.10 198.51.100.1 40000 587\r\nEHLO x\r\n",
		"PROXY TCP6 2001:db8::10 2001:db8::1 40000 587\r\n",
		"PROXY UNKNOWN\r\n",
		"PROXY TCP4 0.0.0.0 198.51.100.1 1 2\r\n",
		"PROXY TCP4 192.0.2.10\r\n",
		"EHLO client.test\r\n",
		"\r\n\r\n\x00\r\nQUIT\n\x21\x11\x00\x0c\xc0\x00\x02\x0a\xc6\x33\x64\x01\x9c\x40\x02\x4b\x16\x03\x01",
		"\r\n\r\n\x00\r\nQUIT\n\x20\x00\x00\x00",
		"\r\n\r\n\x00\r\nQUIT\n\x21\x11\x00\x10\xc0\x00\x02\x0a\xc6\x33\x64\x01\x9c\x40\x02\x4b\x04\x00\x01\x00",
		"\r\n\r\n\x00\r\nQUIT\n\x21\x11\xff\xff",
	} {
		f.Add([]byte(header))
	}
	v1sig, v2sig := []byte("PROXY "), []byte("\r\n\r\n\x00\r\nQUIT\n")
	f.Fuzz(func(t *testing.T, data []byte) {
		reader := bufio.NewReaderSize(bytes.NewReader(data), proxyReadBuffer)
		addr, result, err := parseProxyHeader(reader, socketAddr)
		if err != nil {
			if !errors.Is(err, errProxyHeader) || addr != nil {
				t.Fatalf("parse(%q) = %v, %v: a rejection must wrap errProxyHeader and carry no address", data, addr, err)
			}
			return
		}
		if !bytes.HasPrefix(data, v1sig) && !bytes.HasPrefix(data, v2sig) {
			t.Fatalf("accepted %q without a PROXY signature", data)
		}
		switch result {
		case proxyResultLocal:
			if addr != socketAddr {
				t.Fatalf("LOCAL replaced the socket address with %v", addr)
			}
		case proxyResultProxied:
			ta, ok := addr.(*net.TCPAddr)
			if !ok {
				t.Fatalf("client address %v is not TCP", addr)
			}
			if ip := ta.AddrPort().Addr(); !ip.IsValid() || ip.IsUnspecified() || ip.Is4In6() || ip.Zone() != "" {
				t.Fatalf("unusable client address %v from %q", addr, data)
			}
		default:
			t.Fatalf("accepted %q with result %q", data, result)
		}
		rest, rerr := io.ReadAll(reader)
		if rerr != nil || !bytes.HasSuffix(data, rest) {
			t.Fatalf("the bytes after the header changed: %q is not a suffix of %q", rest, data)
		}
		if consumed := len(data) - len(rest); consumed > 16+int(proxyproto.MaxV2HeaderSize) {
			t.Fatalf("consumed %d bytes, more than the header bound", consumed)
		}
	})
}
