package contentlint

import (
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// shorteners are public URL shortener domains (registrable domains). A
// shortener hides the destination from the reader and from filters, and
// spammers share them, so their reputation is poor.
var shorteners = map[string]bool{
	"bit.ly": true, "bitly.com": true, "tinyurl.com": true, "t.co": true, "goo.gl": true, "ow.ly": true,
	"is.gd": true, "buff.ly": true, "rebrand.ly": true, "cutt.ly": true, "shorturl.at": true, "tiny.cc": true,
	"rb.gy": true, "bl.ink": true, "t.ly": true, "s.id": true, "v.gd": true, "lnkd.in": true, "soo.gd": true,
	"clck.ru": true, "shorte.st": true, "adf.ly": true, "bit.do": true, "mcaf.ee": true, "su.pr": true,
	"qr.ae": true, "po.st": true, "x.co": true, "tr.im": true, "cli.gs": true, "tiny.one": true,
	"shorturl.com": true, "u.to": true, "urlz.fr": true, "snip.ly": true, "trib.al": true, "dlvr.it": true,
	"ift.tt": true, "fb.me": true, "short.gy": true, "rotf.lol": true, "t2m.io": true,
}

// site returns the registrable domain (eTLD+1) of host, or host itself
// when it has none (an IP or a bare public suffix).
func site(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	if s, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return s
	}
	return host
}

// sameSite reports whether a and b share a registrable domain.
func sameSite(a, b string) bool { return site(a) == site(b) }

// isIPHost reports whether host is an IP literal, including the decimal,
// octal and hexadecimal forms browsers accept (http://3232235777/).
func isIPHost(host string) bool {
	h := strings.Trim(host, "[]")
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	if h == "" {
		return false
	}
	for label := range strings.SplitSeq(h, ".") {
		if label == "" || !numericLabel(label) {
			return false
		}
	}
	return true
}

func numericLabel(l string) bool {
	if rest, ok := strings.CutPrefix(strings.ToLower(l), "0x"); ok {
		return rest == "" || strings.Trim(rest, "0123456789abcdef") == ""
	}
	return strings.Trim(l, "0123456789") == ""
}

// mixedScript reports whether one label of host mixes writing systems
// (Latin with Cyrillic or Greek, ...): the classic homoglyph phishing
// domain. Punycode labels are decoded first.
func mixedScript(host string) bool {
	for label := range strings.SplitSeq(strings.ToLower(host), ".") {
		if strings.HasPrefix(label, "xn--") {
			u, err := idna.Punycode.ToUnicode(label)
			if err != nil {
				return true // an undecodable punycode label is obfuscation
			}
			label = u
		}
		if scriptCount(label) > 1 {
			return true
		}
	}
	return false
}

// scripts are the writing systems told apart; letters of any other script
// count as one "other" script.
var scripts = []*unicode.RangeTable{unicode.Latin, unicode.Cyrillic, unicode.Greek, unicode.Armenian}

func scriptCount(label string) int {
	seen := make([]bool, len(scripts)+1)
	n := 0
	for _, r := range label {
		if !unicode.IsLetter(r) {
			continue
		}
		i := len(scripts)
		for j, t := range scripts {
			if unicode.Is(t, r) {
				i = j
				break
			}
		}
		if !seen[i] {
			seen[i] = true
			n++
		}
	}
	return n
}

// link analyzes one URL (href, src, action or a URL in plain text). It
// returns the host of an http(s) URL, or "".
func (s *state) link(raw string, imageSrc bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") {
		return ""
	}
	s.links++
	if s.links > s.lim.MaxLinks {
		s.hit(ContentTooComplex)
		return ""
	}
	scheme, _, _ := strings.Cut(strings.ToLower(stripControl(raw)), ":")
	switch scheme {
	case "javascript", "vbscript":
		s.hit(DangerousURLScheme)
		return ""
	case "data":
		if !imageSrc || !strings.HasPrefix(strings.ToLower(raw), "data:image/") {
			s.hit(DangerousURLScheme)
		}
		return ""
	case "http", "https":
	default:
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := u.Hostname()
	s.host(host)
	return host
}

// host applies the domain rules to a link host.
func (s *state) host(host string) {
	switch {
	case isIPHost(host):
		s.hit(IPLiteralURL)
		return
	case shorteners[site(host)]:
		s.hit(URLShortener)
	}
	if mixedScript(host) {
		s.hit(MixedScriptDomain)
	}
}

// stripControl removes the whitespace and control characters browsers
// ignore inside a scheme ("java\tscript:").
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// textURL finds http(s) URLs in plain text.
var textURL = regexp.MustCompile(`(?i)\bhttps?://[^\s<>"'()]+`)

func (s *state) textLinks(text string) {
	for _, u := range textURL.FindAllString(text, s.lim.MaxLinks+1) {
		s.link(u, false)
	}
}

// displayedDomain returns the domain a link text shows ("example.com",
// "https://www.example.com/x", "www.example.com"), or "" when the text is
// not an address.
var displayedDomain = regexp.MustCompile(`(?i)^(?:https?://)?((?:[\p{L}\p{N}](?:[\p{L}\p{N}\-]{0,61}[\p{L}\p{N}])?\.)+[\p{L}]{2,63})(?::\d{1,5})?(?:[/?#]\S*)?$`)

func linkTextDomain(text string) string {
	m := displayedDomain.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return ""
	}
	return m[1]
}

// hasZeroWidth reports invisible characters used to break up words for
// filters: zero-width space, word joiner, Mongolian vowel separator and a
// byte-order mark after the start. The zero-width (non-)joiners are
// legitimate in emoji sequences and in Arabic and Indic scripts, so they
// count only between two Latin letters ("fr\u200cee").
func hasZeroWidth(s string) bool {
	if !strings.ContainsAny(s, "\u200b\u200c\u200d\u2060\ufeff\u180e") {
		return false
	}
	prev := rune(0)
	runes := []rune(s)
	for i, char := range runes {
		switch char {
		case '\u200b', '\u2060', '\u180e':
			return true
		case '\ufeff':
			if i > 0 {
				return true
			}
		case '\u200c', '\u200d':
			if i+1 < len(runes) && unicode.Is(unicode.Latin, prev) && unicode.Is(unicode.Latin, runes[i+1]) {
				return true
			}
		}
		prev = char
	}
	return false
}

// visibleLen counts non-space characters.
func visibleLen(s string) int {
	n := 0
	for _, r := range s {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}
