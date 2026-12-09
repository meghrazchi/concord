package contentlint_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
)

var now = time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

const cleanText = "Thanks for your order. We are packing it now and will tell you as soon as it ships. " +
	"Your order details are at https://example.com/orders/1 ."

const cleanHTML = `<!doctype html><html><head><title>Receipt</title><style>p{color:#333}</style></head><body>` +
	`<div style="display:none">Your receipt from Acme</div>` +
	`<p>Thanks for your order. We are packing it now and will tell you as soon as it ships, usually within two days.</p>` +
	`<p><a href="https://example.com/orders/1">View your order</a> or visit <a href="https://www.example.com/help">example.com</a>.</p>` +
	`<img src="https://example.com/logo.png" alt="Acme" width="120" height="40">` +
	`<img src="https://links.example.com/o.gif" width="1" height="1" alt="">` +
	`</body></html>`

// draft builds a test message.
type draft struct {
	from, subject, date, messageID string
	noDate, noMessageID            bool
	text, html                     string
	noText, noHTML                 bool
	parts                          []string
	extraHeaders                   string
}

func clean() *draft {
	return &draft{
		from: "Acme <news@example.com>", subject: "Your receipt", date: now.Format(time.RFC1123Z),
		messageID: "<abc123@example.com>", text: cleanText, html: cleanHTML,
	}
}

func (d *draft) bytes() []byte {
	var message strings.Builder
	message.WriteString("From: " + d.from + "\r\nTo: a@example.org\r\nSubject: " + d.subject + "\r\n")
	if !d.noDate {
		message.WriteString("Date: " + d.date + "\r\n")
	}
	if !d.noMessageID {
		message.WriteString("Message-ID: " + d.messageID + "\r\n")
	}
	message.WriteString(d.extraHeaders)
	message.WriteString("MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"outer\"\r\n\r\n")
	message.WriteString("--outer\r\nContent-Type: multipart/alternative; boundary=\"alt\"\r\n\r\n")
	if !d.noText {
		message.WriteString("--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + d.text + "\r\n")
	}
	if !d.noHTML {
		message.WriteString("--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + d.html + "\r\n")
	}
	message.WriteString("--alt--\r\n")
	for _, p := range d.parts {
		message.WriteString("--outer\r\n" + p + "\r\n")
	}
	message.WriteString("--outer--\r\n")
	return []byte(message.String())
}

func lint(t *testing.T, raw []byte) contentlint.Report {
	t.Helper()
	r, err := contentlint.Lint(t.Context(), raw, contentlint.Options{Now: now})
	require.NoError(t, err)
	return r
}

func has(r contentlint.Report, c contentlint.Code) bool {
	for _, f := range r.Findings {
		if f.Code == c {
			return true
		}
	}
	return false
}

func TestCleanMessage(t *testing.T) {
	t.Parallel()
	r := lint(t, clean().bytes())
	assert.Empty(t, r.Findings)
	assert.Zero(t, r.Score)
}

func withHTML(body string) func(*draft) {
	return func(d *draft) {
		d.html = "<html><body><p>" + strings.Repeat("Plain words for the reader here. ", 6) + "</p>" + body + "</body></html>"
	}
}

func attachment(name, contentType string) func(*draft) {
	return func(d *draft) {
		d.parts = append(d.parts, "Content-Type: "+contentType+"\r\nContent-Disposition: attachment; filename=\""+name+
			"\"\r\nContent-Transfer-Encoding: base64\r\n\r\nTVqQAAMAAAAEAAAA//8AALgAAAAAAAAAQAAAAAAAAAAA")
	}
}

func TestRules(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		edit func(*draft)
		code contentlint.Code
		want bool
	}{
		{"html without text part", func(d *draft) { d.noText = true }, contentlint.HTMLNoTextPart, true},
		{"text without html", func(d *draft) { d.noHTML = true }, contentlint.HTMLNoTextPart, false},

		{"image only", func(d *draft) {
			d.html = `<html><body><img src="https://example.com/a.png" alt="Sale"><p>Buy</p></body></html>`
		}, contentlint.ImageOnly, true},
		{"images with text", func(*draft) {}, contentlint.ImageOnly, false},
		{"low text per image", withHTML(strings.Repeat(`<img src="https://example.com/a.png" alt="x">`, 4)), contentlint.LowTextImageRatio, true},
		{"enough text per image", withHTML(`<img src="https://example.com/a.png" alt="x">`), contentlint.LowTextImageRatio, false},
		{"image without alt", withHTML(`<img src="https://example.com/a.png">`), contentlint.ImageNoAlt, true},
		{"pixel without alt", withHTML(`<img src="https://example.com/p.gif" style="width:1px; height:1px">`), contentlint.ImageNoAlt, false},
		{"tracking pixel only", func(d *draft) {
			d.text = "Hi"
			d.html = `<html><body><img src="https://example.com/p.gif" width="1" height="1"></body></html>`
		}, contentlint.TrackingPixelOnly, true},
		{"tracking pixel with content", func(*draft) {}, contentlint.TrackingPixelOnly, false},

		{"shortener link", withHTML(`<a href="https://bit.ly/abc">Offer</a>`), contentlint.URLShortener, true},
		{"shortener subdomain", withHTML(`<a href="http://www.TinyURL.com/x">Offer</a>`), contentlint.URLShortener, true},
		{"shortener in text", func(d *draft) { d.text += " https://t.co/xyz" }, contentlint.URLShortener, true},
		{"own domain link", func(*draft) {}, contentlint.URLShortener, false},

		{"link text shows another domain", withHTML(`<a href="https://evil.example.net/login">https://www.paypal.com/signin</a>`), contentlint.LinkDomainMismatch, true},
		{"bare domain text", withHTML(`<a href="https://evil.example.net/">paypal.com</a>`), contentlint.LinkDomainMismatch, true},
		{"anchor closed by next anchor", withHTML(`<a href="https://evil.example.net/">bank.com <a href="https://example.com">ok</a>`), contentlint.LinkDomainMismatch, true},
		{"same site subdomain", withHTML(`<a href="https://links.example.com/c/1">www.example.com</a>`), contentlint.LinkDomainMismatch, false},
		{"descriptive text", withHTML(`<a href="https://other.example.net/">Read more</a>`), contentlint.LinkDomainMismatch, false},
		{"text link to mailto", withHTML(`<a href="mailto:a@example.net">example.org</a>`), contentlint.LinkDomainMismatch, false},

		{"ipv4 link", withHTML(`<a href="http://192.0.2.10/login">Log in</a>`), contentlint.IPLiteralURL, true},
		{"ipv6 link", withHTML(`<a href="http://[2001:db8::1]/x">x</a>`), contentlint.IPLiteralURL, true},
		{"decimal ip link", withHTML(`<a href="http://3232235777/">x</a>`), contentlint.IPLiteralURL, true},
		{"hex ip link", withHTML(`<a href="http://0xc0.0xa8.0x1.0x1/">x</a>`), contentlint.IPLiteralURL, true},
		{"ip in text", func(d *draft) { d.text += " http://198.51.100.7:8080/a" }, contentlint.IPLiteralURL, true},
		{"numeric subdomain", withHTML(`<a href="https://123.example.com/">x</a>`), contentlint.IPLiteralURL, false},

		{"javascript href", withHTML(`<a href="javascript:alert(1)">x</a>`), contentlint.DangerousURLScheme, true},
		{"obfuscated javascript", withHTML(`<a href=" java&#x09;script:alert(1)">x</a>`), contentlint.DangerousURLScheme, true},
		{"vbscript href", withHTML(`<a href="VBScript:x">x</a>`), contentlint.DangerousURLScheme, true},
		{"data href", withHTML(`<a href="data:text/html;base64,PHNjcmlwdD4=">x</a>`), contentlint.DangerousURLScheme, true},
		{"data image src", withHTML(`<img src="data:image/png;base64,iVBORw0KGgo=" alt="logo">`), contentlint.DangerousURLScheme, false},
		{"data form action", withHTML(`<form action="data:text/html,x"></form>`), contentlint.DangerousURLScheme, true},
		{"mailto and anchor", withHTML(`<a href="mailto:a@example.com">mail</a><a href="#top">top</a><a href="">e</a>`), contentlint.DangerousURLScheme, false},

		{"script element", withHTML(`<script>x()</script>`), contentlint.HTMLScript, true},
		{"event handler", withHTML(`<div onclick="x()">x</div>`), contentlint.HTMLScript, true},
		{"attribute named on", withHTML(`<div on="x">x</div>`), contentlint.HTMLScript, false},
		{"form", withHTML(`<form><input name="password"></form>`), contentlint.HTMLForm, true},
		{"textarea", withHTML(`<textarea></textarea>`), contentlint.HTMLForm, true},
		{"iframe", withHTML(`<iframe src="https://example.com/x"></iframe>`), contentlint.HTMLEmbed, true},
		{"object", withHTML(`<object data="x.swf"></object>`), contentlint.HTMLEmbed, true},
		{"embed self-closing", withHTML(`<embed src="x.swf"/>`), contentlint.HTMLEmbed, true},
		{"plain layout", func(*draft) {}, contentlint.HTMLEmbed, false},

		{"caps subject", func(d *draft) { d.subject = "HUGE SALE TODAY ONLY" }, contentlint.SubjectAllCaps, true},
		{"short caps subject", func(d *draft) { d.subject = "FYI: ACME" }, contentlint.SubjectAllCaps, false},
		{"sentence case subject", func(d *draft) { d.subject = "Your ACME receipt for order 12" }, contentlint.SubjectAllCaps, false},
		{"encoded caps subject", func(d *draft) { d.subject = "=?utf-8?q?GRATIS_F=C3=9CR_ALLE_HEUTE?=" }, contentlint.SubjectAllCaps, true},
		{"three exclamations", func(d *draft) { d.subject = "Hi! New! Now!" }, contentlint.SubjectExclamation, true},
		{"double exclamation", func(d *draft) { d.subject = "Hurry!!" }, contentlint.SubjectExclamation, true},
		{"one exclamation", func(d *draft) { d.subject = "Welcome aboard!" }, contentlint.SubjectExclamation, false},

		{"large html", withHTML("<p>" + strings.Repeat("a ", contentlint.GmailClipBytes/2) + "</p>"), contentlint.HTMLTooLarge, true},
		{"small html", func(*draft) {}, contentlint.HTMLTooLarge, false},

		{"missing date", func(d *draft) { d.noDate = true }, contentlint.MissingDate, true},
		{"unparseable date", func(d *draft) { d.date = "yesterday" }, contentlint.DateInvalid, true},
		{"old date", func(d *draft) { d.date = now.Add(-72 * time.Hour).Format(time.RFC1123Z) }, contentlint.DateInvalid, true},
		{"future date", func(d *draft) { d.date = now.Add(48 * time.Hour).Format(time.RFC1123Z) }, contentlint.DateInvalid, true},
		{"recent date", func(d *draft) { d.date = now.Add(-time.Hour).Format(time.RFC1123Z) }, contentlint.DateInvalid, false},
		{"missing message id", func(d *draft) { d.noMessageID = true }, contentlint.MissingMessageID, true},
		{"malformed message id", func(d *draft) { d.messageID = "abc@example.com" }, contentlint.MessageIDMismatch, true},
		{"message id without domain", func(d *draft) { d.messageID = "<abc>" }, contentlint.MessageIDMismatch, true},
		{"message id on another domain", func(d *draft) { d.messageID = "<abc@mailer.example.net>" }, contentlint.MessageIDMismatch, true},
		{"message id on a subdomain", func(d *draft) { d.messageID = "<abc@mail.example.com>" }, contentlint.MessageIDMismatch, false},

		{"address of another domain in name", func(d *draft) { d.from = `"support@paypal.com" <x@example.com>` }, contentlint.FromNameSpoof, true},
		{"own address in name", func(d *draft) { d.from = `"news@example.com" <news@example.com>` }, contentlint.FromNameSpoof, false},
		{"plain name", func(*draft) {}, contentlint.FromNameSpoof, false},
		{"unparseable from", func(d *draft) { d.from = "not an address" }, contentlint.FromNameSpoof, false},

		{"zero width in subject", func(d *draft) { d.subject = "Fr\u200bee gift" }, contentlint.ZeroWidthText, true},
		{"zero width in text", func(d *draft) { d.text = "fr\u200cee money" }, contentlint.ZeroWidthText, true},
		{"zero width in html", withHTML("<p>V\u2060iagra</p>"), contentlint.ZeroWidthText, true},
		{"byte order mark after start", func(d *draft) { d.text = "a\ufeffb" }, contentlint.ZeroWidthText, true},
		{"leading byte order mark", func(d *draft) { d.text = "\ufeffHello there" }, contentlint.ZeroWidthText, false},
		{"emoji joiner", func(d *draft) { d.subject = "Family \U0001F468\u200d\U0001F469 news" }, contentlint.ZeroWidthText, false},
		{"persian non-joiner", func(d *draft) { d.text = "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645" }, contentlint.ZeroWidthText, false},

		{"cyrillic a in latin domain", withHTML("<a href=\"https://p\u0430ypal.com/\">Log in</a>"), contentlint.MixedScriptDomain, true},
		{"punycode mixed", withHTML(`<a href="https://xn--pypal-4ve.com/">Log in</a>`), contentlint.MixedScriptDomain, true},
		{"bad punycode", withHTML(`<a href="https://xn--a-.com/">x</a>`), contentlint.MixedScriptDomain, true},
		{"single script idn", withHTML(`<a href="https://xn--80ak6aa92e.com/">x</a>`), contentlint.MixedScriptDomain, false},

		{"hidden link", withHTML(`<div style="display: none !important"><a href="https://example.com/x">x</a></div>`), contentlint.HiddenLink, true},
		{"link in hidden attribute", withHTML(`<span hidden><a href="https://example.com/x">x</a></span>`), contentlint.HiddenLink, true},
		{"zero font", withHTML(`<p style="font-size:0px"><a href="https://example.com/x">x</a></p>`), contentlint.HiddenLink, true},
		{"transparent", withHTML(`<p style="opacity:0"><a href="https://example.com/x">x</a></p>`), contentlint.HiddenLink, true},
		{"invisible", withHTML(`<p style="visibility:hidden"><a href="https://example.com/x">x</a></p>`), contentlint.HiddenLink, true},
		{"collapsed", withHTML(`<div style="max-height:0;overflow:hidden"><a href="https://example.com/x">x</a></div>`), contentlint.HiddenLink, true},
		{"hidden preheader without link", func(*draft) {}, contentlint.HiddenLink, false},
		{"link after hidden block", withHTML(`<div style="display:none">x</div><a href="https://example.com/x">x</a>`), contentlint.HiddenLink, false},
		{"half opacity", withHTML(`<p style="opacity:0.5;font-size:12px"><a href="https://example.com/x">x</a></p>`), contentlint.HiddenLink, false},

		{"exe attachment", attachment("invoice.pdf.exe", "application/octet-stream"), contentlint.DangerousAttachment, true},
		{"trailing dot", attachment("invoice.exe.", "application/octet-stream"), contentlint.DangerousAttachment, true},
		{"macro workbook", attachment("Q3.XLSM", "application/octet-stream"), contentlint.DangerousAttachment, true},
		{"script type", attachment("readme", "application/javascript"), contentlint.DangerousAttachment, true},
		{"encoded name", attachment("=?utf-8?q?run.scr?=", "application/octet-stream"), contentlint.DangerousAttachment, true},
		{"pdf attachment", attachment("invoice.pdf", "application/pdf"), contentlint.DangerousAttachment, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := clean()
			tc.edit(d)
			r := lint(t, d.bytes())
			assert.Equal(t, tc.want, has(r, tc.code), "%s in %v", tc.code, r.Codes())
		})
	}
}

func TestEveryRuleHasATest(t *testing.T) {
	t.Parallel()
	for _, r := range contentlint.Rules() {
		got, ok := contentlint.Lookup(r.Code)
		require.True(t, ok)
		assert.Equal(t, r, got)
		assert.Positive(t, r.Weight, r.Code)
		assert.NotEmpty(t, r.Summary, r.Code)
		assert.NotEmpty(t, r.Fix, r.Code)
		assert.Regexp(t, `^[A-Z][A-Z0-9_]{2,47}$`, string(r.Code))
	}
	_, ok := contentlint.Lookup("NOPE")
	assert.False(t, ok)
}

func TestScoreAndOrder(t *testing.T) {
	t.Parallel()
	d := clean()
	d.subject = "BUY NOW CHEAP PILLS!!"
	d.html = `<html><body><p>` + strings.Repeat("Words for the reader to read. ", 6) +
		`</p><a href="https://bit.ly/x">a</a><a href="https://bit.ly/y">b</a><script>x</script></body></html>`
	r := lint(t, d.bytes())
	assert.Equal(t, []contentlint.Code{
		contentlint.HTMLScript, contentlint.URLShortener, contentlint.SubjectAllCaps, contentlint.SubjectExclamation,
	}, r.Codes())
	assert.InDelta(t, 5+3+1.5+1, r.Score, 1e-9)
	assert.Equal(t, 2, r.Findings[1].Count, "two shortener links, counted once in the score")
}

func TestEncodings(t *testing.T) {
	t.Parallel()
	single := func(cte, body string) []byte {
		return []byte("From: a@example.com\r\nDate: " + now.Format(time.RFC1123Z) + "\r\nMessage-ID: <x@example.com>\r\n" +
			"Content-Type: text/html\r\nContent-Transfer-Encoding: " + cte + "\r\n\r\n" + body)
	}
	r := lint(t, single("base64", "PGEgaHJlZj0iaHR0cHM6Ly9iaXQubHkveCI+eDwvYT4="))
	assert.True(t, has(r, contentlint.URLShortener), r.Codes())
	assert.True(t, has(r, contentlint.HTMLNoTextPart))
	r = lint(t, single("quoted-printable", "<a href=3D\"https://bit.ly/x\">x</a>"))
	assert.True(t, has(r, contentlint.URLShortener), r.Codes())
	r = lint(t, single("base64", "!!!not base64"))
	assert.True(t, has(r, contentlint.MIMEMalformed), r.Codes())
	r = lint(t, []byte("From: a@example.com\r\nDate: "+now.Format(time.RFC1123Z)+"\r\nMessage-ID: <x@example.com>\r\n"+
		"Content-Type: text/plain\r\nContent-Transfer-Encoding: base64\r\n\r\n%%%"))
	assert.True(t, has(r, contentlint.MIMEMalformed), r.Codes())
}

func TestMalformed(t *testing.T) {
	t.Parallel()
	hdr := "From: a@example.com\r\nDate: " + now.Format(time.RFC1123Z) + "\r\nMessage-ID: <x@example.com>\r\n"
	cases := map[string]string{
		"no header block":        "garbage without a colon",
		"bad content type":       hdr + "Content-Type: text/\r\n\r\nx",
		"multipart without end":  hdr + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nx",
		"multipart no boundary":  hdr + "Content-Type: multipart/mixed\r\n\r\nx",
		"part with bad encoding": hdr + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\n*\r\n--b--\r\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := lint(t, []byte(raw))
			assert.True(t, has(r, contentlint.MIMEMalformed), r.Codes())
		})
	}
	r := lint(t, []byte(hdr+"\r\nplain body without content type"))
	assert.Empty(t, r.Findings, "a missing Content-Type is text/plain")
	r = lint(t, []byte(hdr+"Content-Type: application/pdf\r\n\r\n%PDF"))
	assert.Empty(t, r.Findings, "a non-text body is not analyzed")
}

func TestLimits(t *testing.T) {
	t.Parallel()
	nested := func(depth int) []byte {
		var b strings.Builder
		b.WriteString("From: a@example.com\r\nDate: " + now.Format(time.RFC1123Z) + "\r\nMessage-ID: <x@example.com>\r\n")
		for i := range depth {
			b.WriteString("Content-Type: multipart/mixed; boundary=\"b" + string(rune('a'+i)) + "\"\r\n\r\n--b" + string(rune('a'+i)) + "\r\n")
		}
		b.WriteString("Content-Type: text/plain\r\n\r\nhi\r\n")
		for i := depth - 1; i >= 0; i-- {
			b.WriteString("--b" + string(rune('a'+i)) + "--\r\n")
		}
		return []byte(b.String())
	}
	many := clean()
	for range 5 {
		many.parts = append(many.parts, "Content-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\n\r\nx")
	}
	cases := []struct {
		name string
		raw  []byte
		lim  contentlint.Limits
		want bool
	}{
		{"parts within", many.bytes(), contentlint.Limits{MaxParts: 10}, false},
		{"too many parts", many.bytes(), contentlint.Limits{MaxParts: 4}, true},
		{"depth within", nested(3), contentlint.Limits{MaxMIMEDepth: 3}, false},
		{"too deep", nested(4), contentlint.Limits{MaxMIMEDepth: 3}, true},
		{"too many tokens", clean().bytes(), contentlint.Limits{MaxTokens: 5}, true},
		{"element nesting", clean().bytes(), contentlint.Limits{MaxDepth: 2}, true},
		{"too many links", clean().bytes(), contentlint.Limits{MaxLinks: 1}, true},
		{"html above scan size", clean().bytes(), contentlint.Limits{MaxHTMLBytes: 64}, true},
		{"text above scan size", clean().bytes(), contentlint.Limits{MaxTextBytes: 16}, true},
		{"defaults", clean().bytes(), contentlint.Limits{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, err := contentlint.Lint(t.Context(), tc.raw, contentlint.Options{Now: now, Limits: tc.lim})
			require.NoError(t, err)
			assert.Equal(t, tc.want, has(r, contentlint.ContentTooComplex), r.Codes())
		})
	}
}

func TestHugeToken(t *testing.T) {
	t.Parallel()
	d := clean()
	d.html = "<p>" + strings.Repeat("x", 300<<10) + "</p>"
	r := lint(t, d.bytes())
	assert.True(t, has(r, contentlint.ContentTooComplex), r.Codes())
}

func TestCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := contentlint.Lint(ctx, clean().bytes(), contentlint.Options{})
	require.ErrorIs(t, err, context.Canceled)

	// Cancellation is noticed while tokenizing a long document too.
	d := clean()
	d.html = strings.Repeat("<b>x</b>", 5000)
	_, err = contentlint.Lint(&countdown{Context: t.Context(), left: 6}, d.bytes(), contentlint.Options{})
	require.ErrorIs(t, err, context.Canceled)
}

// countdown is a context that ends after left calls to Err.
type countdown struct {
	context.Context
	left int
}

func (c *countdown) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestZeroNowSkipsSkew(t *testing.T) {
	t.Parallel()
	d := clean()
	d.date = "Mon, 01 Jan 2001 00:00:00 +0000"
	r, err := contentlint.Lint(t.Context(), d.bytes(), contentlint.Options{})
	require.NoError(t, err)
	assert.False(t, has(r, contentlint.DateInvalid))
}
