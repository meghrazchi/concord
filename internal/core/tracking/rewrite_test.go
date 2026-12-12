package tracking_test

import (
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/tracking"
)

const trackHost = "links.acme.test"

var clickURLPattern = regexp.MustCompile(`https://links\.acme\.test/c/([A-Za-z0-9_-]+)`)

func newRewriter(t *testing.T, never ...string) (*tracking.Rewriter, *tracking.Codec) {
	t.Helper()
	codec := newCodec(t, secretA)
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{
		Codec: codec, Now: func() time.Time { return epoch }, TokenTTL: 48 * time.Hour, NeverRewrite: never,
	})
	require.NoError(t, err)
	return rewriter, codec
}

func target(recipient int) tracking.Target {
	return tracking.Target{OrgID: org, MessageID: msg, Recipient: recipient, Host: trackHost}
}

// htmlMessage is a single-part text/html message with 7bit encoding.
func htmlMessage(extraHeaders, html string) []byte {
	return []byte("From: news@acme.test\r\nTo: ana@example.org\r\nSubject: Hi\r\nMIME-Version: 1.0\r\n" + extraHeaders +
		"Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 7bit\r\n\r\n" + html + "\r\n")
}

// destinations returns the destinations of the click tokens in out, in order.
func destinations(t *testing.T, codec *tracking.Codec, out string) []string {
	t.Helper()
	urls := make([]string, 0, 4)
	for _, m := range clickURLPattern.FindAllStringSubmatch(out, -1) {
		token, err := codec.Decode(m[1])
		require.NoError(t, err)
		require.Equal(t, tracking.KindClick, token.Kind)
		urls = append(urls, token.URL)
	}
	if len(urls) == 0 {
		return nil
	}
	return urls
}

func TestRewriteHTMLTable(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t, "https://unsub.concord.test/u/")
	for name, tc := range map[string]struct {
		html string
		want []string // destinations that were rewritten, in order
	}{
		"plain link":              {`<a href="https://shop.acme.test/sale">Sale</a>`, []string{"https://shop.acme.test/sale"}},
		"http link":               {`<a href="http://shop.acme.test/sale">Sale</a>`, []string{"http://shop.acme.test/sale"}},
		"two links in order":      {`<a href="https://a.test/1">1</a> <a href="https://b.test/2">2</a>`, []string{"https://a.test/1", "https://b.test/2"}},
		"uppercase tag and attr":  {`<A HREF="https://a.test/up">x</A>`, []string{"https://a.test/up"}},
		"single quotes":           {`<a href='https://a.test/sq'>x</a>`, []string{"https://a.test/sq"}},
		"unquoted":                {`<a href=https://a.test/uq>x</a>`, []string{"https://a.test/uq"}},
		"entities are decoded":    {`<a href="https://a.test/?a=1&amp;b=2">x</a>`, []string{"https://a.test/?a=1&b=2"}},
		"whitespace around":       {"<a href=\"  https://a.test/ws \">x</a>", []string{"https://a.test/ws"}},
		"other attributes kept":   {`<a class="btn" href="https://a.test/k" target="_blank">x</a>`, []string{"https://a.test/k"}},
		"attribute before href":   {`<a id="x" title="a &quot;q&quot;" href="https://a.test/t">x</a>`, []string{"https://a.test/t"}},
		"first href wins":         {`<a href="https://a.test/first" href="https://evil.test/second">x</a>`, []string{"https://a.test/first"}},
		"link in table":           {`<table><tr><td><a href="https://a.test/t">x</a></td></tr></table>`, []string{"https://a.test/t"}},
		"self closing anchor":     {`<a href="https://a.test/sc" />x`, []string{"https://a.test/sc"}},
		"mailto":                  {`<a href="mailto:a@b.test">x</a>`, nil},
		"tel":                     {`<a href="tel:+4912345">x</a>`, nil},
		"sms":                     {`<a href="sms:+4912345">x</a>`, nil},
		"javascript":              {`<a href="javascript:alert(1)">x</a>`, nil},
		"fragment":                {`<a href="#top">x</a>`, nil},
		"relative":                {`<a href="/relative">x</a>`, nil},
		"protocol relative":       {`<a href="//cdn.test/x">x</a>`, nil},
		"no href":                 {`<a name="anchor">x</a>`, nil},
		"empty href":              {`<a href="">x</a>`, nil},
		"opt out attribute":       {`<a data-concord-no-track href="https://a.test/n">x</a>`, nil},
		"opt out attribute value": {`<a href="https://a.test/n" data-concord-no-track="true">x</a>`, nil},
		"platform unsubscribe":    {`<a href="https://unsub.concord.test/u/TOKEN">x</a>`, nil},
		"unsubscribe in path":     {`<a href="https://a.test/unsubscribe?u=1">x</a>`, nil},
		"unsubscribe uppercase":   {`<a href="https://a.test/UnSubscribe">x</a>`, nil},
		"opt-out link":            {`<a href="https://a.test/opt-out">x</a>`, nil},
		"optout link":             {`<a href="https://a.test/optout">x</a>`, nil},
		"userinfo":                {`<a href="https://user:pw@a.test/x">x</a>`, nil},
		"non ascii":               {`<a href="https://a.test/café">x</a>`, nil},
		"space inside":            {`<a href="https://a.test/a b">x</a>`, nil},
		"too long":                {`<a href="https://a.test/` + strings.Repeat("x", tracking.MaxURLBytes) + `">x</a>`, nil},
		"only rewritable ones":    {`<a href="mailto:a@b.test">m</a><a href="https://a.test/ok">o</a><a href="tel:1">t</a>`, []string{"https://a.test/ok"}},
		"img src untouched":       {`<img src="https://a.test/i.png"><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"link element untouched":  {`<link href="https://a.test/s.css"><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"area untouched":          {`<map><area href="https://a.test/area"></map><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"script text untouched":   {`<script>var a = '<a href="https://a.test/js">x</a>';</script><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"style text untouched":    {`<style>a[href="https://a.test/css"]{}</style><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"comment untouched":       {`<!-- <a href="https://a.test/c">x</a> --><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"textarea untouched":      {`<textarea><a href="https://a.test/t">x</a></textarea><a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"unclosed anchor":         {`<a href="https://a.test/u">never closed <b>bold`, []string{"https://a.test/u"}},
		"unclosed tag at end":     {`<a href="https://a.test/ok">o</a><a href="https://a.test/bad`, []string{"https://a.test/ok"}},
		"stray angle brackets":    {`1 < 2 <<<>>> <a href="https://a.test/ok">o</a>`, []string{"https://a.test/ok"}},
		"nested anchors":          {`<a href="https://a.test/1"><a href="https://a.test/2">x</a></a>`, []string{"https://a.test/1", "https://a.test/2"}},
		"no links at all":         {`<p>hello</p>`, nil},
		"empty html":              {``, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			res, err := rewriter.Rewrite(t.Context(), htmlMessage("", tc.html), target(2))
			require.NoError(t, err)
			require.Equal(t, tracking.OutcomeRewritten, res.Outcome, "an HTML part always gets the open pixel")
			out := string(res.Message)
			assert.Equal(t, tc.want, destinations(t, codec, out))
			assert.Equal(t, len(tc.want), res.Links)
			assert.Equal(t, 1, strings.Count(out, "/o/"), "exactly one open pixel")
			// The original destinations never survive next to a tracked link.
			for _, dest := range tc.want {
				assert.NotContains(t, out, `href="`+dest+`"`)
			}
		})
	}
}

func TestAlreadyTrackedLinksStayAsTheyAre(t *testing.T) {
	t.Parallel()
	rewriter, _ := newRewriter(t)
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", `<a href="https://links.acme.test/c/abc">x</a><a href="https://links.acme.test">y</a>`), target(0))
	require.NoError(t, err)
	assert.Zero(t, res.Links)
	assert.Contains(t, string(res.Message), `href="https://links.acme.test/c/abc"`)
}

func TestRewriteKeepsOtherAttributesAndMarkup(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	html := `<p style="color:red">Hi &amp; welcome</p><a class="btn" id='b' href="https://a.test/x?y=1&amp;z=2" target="_blank">Go</a><br/>`
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", html), target(0))
	require.NoError(t, err)
	out := string(res.Message)
	assert.Contains(t, out, `<p style="color:red">Hi &amp; welcome</p>`, "untouched markup is byte for byte")
	assert.Contains(t, out, `class="btn" id="b"`)
	assert.Contains(t, out, `target="_blank">Go</a><br/>`)
	assert.Equal(t, []string{"https://a.test/x?y=1&z=2"}, destinations(t, codec, out))
}

func TestOpenPixelPlacementAndTokens(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	for name, html := range map[string]string{
		"before body end": `<html><body><p>x</p></body></html>`, "no body": `<p>x</p>`, "uppercase body": `<BODY><p>x</p></BODY>`,
	} {
		res, err := rewriter.Rewrite(t.Context(), htmlMessage("", html), target(7))
		require.NoError(t, err, name)
		out := string(res.Message)
		pixel := regexp.MustCompile(`<img src="https://links\.acme\.test/o/([A-Za-z0-9_-]+)" width="1" height="1" alt=""`).FindStringSubmatch(out)
		require.Len(t, pixel, 2, name)
		token, err := codec.Decode(pixel[1])
		require.NoError(t, err, name)
		assert.Equal(t, tracking.KindOpen, token.Kind)
		assert.Equal(t, 7, token.Recipient)
		assert.Equal(t, org, token.OrgID)
		assert.Equal(t, msg, token.MessageID)
		assert.Equal(t, epoch.Add(48*time.Hour), token.ExpiresAt, "expiry is now plus the lifetime")
		if strings.Contains(strings.ToLower(html), "</body>") {
			assert.Less(t, strings.Index(out, "/o/"), strings.Index(strings.ToLower(out), "</body>"), name+": the pixel is inside the body")
		}
	}
}

func TestClickTokensCarryMessageRecipientAndLinkIndex(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", `<a href="https://a.test/0">0</a><a href="mailto:x@y.test">m</a><a href="https://a.test/1">1</a>`), target(5))
	require.NoError(t, err)
	links := make([]int, 0, 2)
	for _, m := range clickURLPattern.FindAllStringSubmatch(string(res.Message), -1) {
		token, err := codec.Decode(m[1])
		require.NoError(t, err)
		assert.Equal(t, 5, token.Recipient)
		assert.Equal(t, msg, token.MessageID)
		assert.Equal(t, epoch.Add(48*time.Hour), token.ExpiresAt)
		links = append(links, token.Link)
	}
	assert.Equal(t, []int{0, 1}, links, "the index counts rewritten links only")
}

func TestListUnsubscribeURLsAreNeverRewritten(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	headers := "List-Unsubscribe: <mailto:u@acme.test>, <https://acme.test/leave/abc>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	res, err := rewriter.Rewrite(t.Context(), htmlMessage(headers, `<a href="https://acme.test/leave/abc">Leave</a><a href="https://acme.test/shop">Shop</a>`), target(0))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://acme.test/shop"}, destinations(t, codec, string(res.Message)))
	assert.Contains(t, string(res.Message), `href="https://acme.test/leave/abc"`)
	assert.Contains(t, string(res.Message), "List-Unsubscribe: <mailto:u@acme.test>, <https://acme.test/leave/abc>", "headers are untouched")
}

func TestNeverRewritePrefixes(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t, "https://prefs.acme.test/")
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", `<a href="https://prefs.acme.test/manage">m</a><a href="https://acme.test/x">x</a>`), target(0))
	require.NoError(t, err)
	assert.Equal(t, []string{"https://acme.test/x"}, destinations(t, codec, string(res.Message)))
}

func TestPlainTextIsNeverTouched(t *testing.T) {
	t.Parallel()
	rewriter, _ := newRewriter(t)
	text := []byte("From: a@acme.test\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nvisit https://a.test/x now\r\n")
	res, err := rewriter.Rewrite(t.Context(), text, target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.OutcomeNoHTML, res.Outcome)
	assert.Equal(t, text, res.Message)
	assert.Zero(t, res.Links)

	noType := []byte("From: a@acme.test\r\n\r\n<a href=\"https://a.test/x\">x</a>\r\n")
	res, err = rewriter.Rewrite(t.Context(), noType, target(0))
	require.NoError(t, err)
	assert.Equal(t, noType, res.Message, "without a content type the body is text/plain")
}

const alternative = "From: news@acme.test\r\nTo: ana@example.org\r\nSubject: Hi\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/alternative; boundary=\"BOUND\"\r\n\r\nThis is a multi-part message.\r\n" +
	"--BOUND\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 7bit\r\n\r\nvisit https://a.test/text\r\n" +
	"--BOUND\r\nContent-Type: text/html; charset=utf-8\r\n%s\r\n\r\n%s\r\n--BOUND--\r\nepilogue\r\n"

func TestRewriteMultipartAlternativeLeavesTextAlone(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	raw := []byte(strings.Replace(strings.Replace(alternative, "%s", "Content-Transfer-Encoding: 7bit", 1), "%s", `<a href="https://a.test/html">x</a>`, 1))
	res, err := rewriter.Rewrite(t.Context(), raw, target(1))
	require.NoError(t, err)
	out := string(res.Message)
	assert.Contains(t, out, "visit https://a.test/text\r\n", "the plain-text part keeps its link")
	assert.Equal(t, []string{"https://a.test/html"}, destinations(t, codec, out))
	assert.True(t, strings.HasPrefix(out, "From: news@acme.test\r\n"))
	assert.Contains(t, out, "This is a multi-part message.\r\n--BOUND\r\n", "the preamble is kept")
	assert.True(t, strings.HasSuffix(out, "\r\n--BOUND--\r\nepilogue\r\n"), "the closing delimiter and epilogue are kept")
	assert.Equal(t, 1, strings.Count(out, "--BOUND--"))
	assert.Equal(t, 3, strings.Count(out, "--BOUND"))

	parsed, err := mail.ReadMessage(strings.NewReader(out))
	require.NoError(t, err, "the result still parses")
	assert.Equal(t, "Hi", parsed.Header.Get("Subject"))
}

func TestRewriteQuotedPrintableAndBase64Parts(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	html := `<p>café ✓</p><a href="https://a.test/qp?x=1&y=2">x</a>`

	var qp strings.Builder
	w := quotedprintable.NewWriter(&qp)
	_, err := w.Write([]byte(html))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	res, err := rewriter.Rewrite(t.Context(), []byte(strings.Replace(strings.Replace(alternative, "%s", "Content-Transfer-Encoding: quoted-printable", 1), "%s", qp.String(), 1)), target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.OutcomeRewritten, res.Outcome)
	assert.Contains(t, string(res.Message), "Content-Transfer-Encoding: quoted-printable")
	body := htmlBody(t, string(res.Message))
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	require.NoError(t, err)
	assert.Contains(t, string(decoded), "<p>café ✓</p>", "non-ASCII text survives the re-encoding")
	assert.Equal(t, []string{"https://a.test/qp?x=1&y=2"}, destinations(t, codec, string(decoded)))

	enc := base64.StdEncoding.EncodeToString([]byte(html))
	res, err = rewriter.Rewrite(t.Context(), []byte(strings.Replace(strings.Replace(alternative, "%s", "Content-Transfer-Encoding: base64", 1), "%s", enc, 1)), target(0))
	require.NoError(t, err)
	body = htmlBody(t, string(res.Message))
	for line := range strings.SplitSeq(body, "\r\n") {
		assert.LessOrEqual(t, len(line), 76, "base64 lines are wrapped")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body, "\r\n", ""))
	require.NoError(t, err)
	assert.Contains(t, string(raw), "<p>café ✓</p>")
	assert.Equal(t, []string{"https://a.test/qp?x=1&y=2"}, destinations(t, codec, string(raw)))
}

// htmlBody returns the body of the text/html part of an alternative message.
func htmlBody(t *testing.T, message string) string {
	t.Helper()
	_, afterHTML, found := strings.Cut(message, "Content-Type: text/html; charset=utf-8\r\n")
	require.True(t, found)
	_, rest, found := strings.Cut(afterHTML, "\r\n\r\n")
	require.True(t, found)
	body, _, found := strings.Cut(rest, "\r\n--BOUND--")
	require.True(t, found)
	return body
}

func TestLongRewrittenLinesSwitchToQuotedPrintable(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	var html strings.Builder
	for range 5 {
		html.WriteString(`<a href="https://a.test/` + strings.Repeat("p", 400) + `">x</a>`)
	}
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", html.String()), target(0))
	require.NoError(t, err)
	out := string(res.Message)
	assert.Contains(t, out, "Content-Transfer-Encoding: quoted-printable")
	assert.NotContains(t, out, "Content-Transfer-Encoding: 7bit")
	assert.Equal(t, 1, strings.Count(out, "Content-Transfer-Encoding:"))
	for line := range strings.SplitSeq(out, "\r\n") {
		assert.LessOrEqual(t, len(line), 998, "no line exceeds RFC 5322")
	}
	_, body, _ := strings.Cut(out, "\r\n\r\n")
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	require.NoError(t, err)
	assert.Len(t, destinations(t, codec, string(decoded)), 5)
}

func TestRewriteNestedMultipartAndMultipleHTMLParts(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	raw := "From: a@acme.test\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: multipart/alternative; boundary=inner\r\n\r\n" +
		"--inner\r\nContent-Type: text/plain\r\n\r\nplain https://a.test/p\r\n" +
		"--inner\r\nContent-Type: text/html; charset=us-ascii\r\n\r\n<a href=\"https://a.test/first\">1</a>\r\n" +
		"--inner--\r\n" +
		"--outer\r\nContent-Type: text/html; charset=iso-8859-1\r\n\r\n<a href=\"https://a.test/second\">2</a>\r\n" +
		"--outer\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nJVBERi0=\r\n" +
		"--outer--\r\n"
	res, err := rewriter.Rewrite(t.Context(), []byte(raw), target(0))
	require.NoError(t, err)
	out := string(res.Message)
	assert.Equal(t, []string{"https://a.test/first", "https://a.test/second"}, destinations(t, codec, out))
	assert.Equal(t, 1, strings.Count(out, "/o/"), "the open pixel is added once, to the first HTML part")
	assert.Less(t, strings.Index(out, "/o/"), strings.Index(out, "--inner--"))
	assert.Contains(t, out, "plain https://a.test/p")
	assert.Contains(t, out, "JVBERi0=", "attachments are untouched")
}

func TestRewriteLFLineEndings(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	raw := "From: a@acme.test\nContent-Type: multipart/alternative; boundary=b\n\n--b\nContent-Type: text/html\n\n<a href=\"https://a.test/lf\">x</a>\n--b--\n"
	res, err := rewriter.Rewrite(t.Context(), []byte(raw), target(0))
	require.NoError(t, err)
	out := string(res.Message)
	assert.Equal(t, []string{"https://a.test/lf"}, destinations(t, codec, out))
	assert.NotContains(t, out, "\r", "line endings are kept")
}

func TestRewriteLeavesWhatItCannotHandle(t *testing.T) {
	t.Parallel()
	rewriter, _ := newRewriter(t)
	html := `<a href="https://a.test/x">x</a>`
	big := `<a href="https://a.test/x">x</a>` + strings.Repeat("<p>filler</p>", tracking.MaxHTMLBytes/13+10)
	for name, tc := range map[string]struct {
		raw     string
		outcome tracking.Outcome
	}{
		"utf-16":                 {"Content-Type: text/html; charset=utf-16\r\n\r\n" + html, tracking.OutcomeSkipped},
		"iso-2022-jp":            {"Content-Type: text/html; charset=iso-2022-jp\r\n\r\n" + html, tracking.OutcomeSkipped},
		"unknown encoding":       {"Content-Type: text/html\r\nContent-Transfer-Encoding: x-uuencode\r\n\r\n" + html, tracking.OutcomeMalformed},
		"broken base64":          {"Content-Type: text/html\r\nContent-Transfer-Encoding: base64\r\n\r\n%%%not base64", tracking.OutcomeMalformed},
		"too large":              {"Content-Type: text/html\r\n\r\n" + big, tracking.OutcomeSkipped},
		"broken content type":    {"Content-Type: ;;;\r\n\r\n" + html, tracking.OutcomeNoHTML},
		"multipart no boundary":  {"Content-Type: multipart/mixed\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n" + html + "\r\n--b--\r\n", tracking.OutcomeNoHTML},
		"multipart wrong bound":  {"Content-Type: multipart/mixed; boundary=zzz\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n" + html + "\r\n--b--\r\n", tracking.OutcomeNoHTML},
		"no blank line":          {"Content-Type: text/html", tracking.OutcomeNoHTML},
		"empty message":          {"", tracking.OutcomeNoHTML},
		"malformed header block": {"no colon here\r\n\r\n" + html, tracking.OutcomeNoHTML},
		"rfc822 attachment":      {"Content-Type: message/rfc822\r\n\r\nContent-Type: text/html\r\n\r\n" + html, tracking.OutcomeNoHTML},
	} {
		res, err := rewriter.Rewrite(t.Context(), []byte(tc.raw), target(0))
		require.NoError(t, err, name)
		assert.Equal(t, tc.outcome, res.Outcome, name)
		assert.Equal(t, tc.raw, string(res.Message), name+": the message is sent as it is")
		assert.Zero(t, res.Links, name)
	}
}

func TestRewriteDepthIsBounded(t *testing.T) {
	t.Parallel()
	rewriter, _ := newRewriter(t)
	raw := "Content-Type: text/html\r\n\r\n<a href=\"https://a.test/x\">x</a>"
	for i := 12; i > 0; i-- {
		b := "b" + strconv.Itoa(i)
		raw = "Content-Type: multipart/mixed; boundary=" + b + "\r\n\r\n--" + b + "\r\n" + raw + "\r\n--" + b + "--\r\n"
	}
	res, err := rewriter.Rewrite(t.Context(), []byte(raw), target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.OutcomeNoHTML, res.Outcome, "HTML below the depth limit is not searched for")
}

func TestRewriteRewritesAtMostMaxLinks(t *testing.T) {
	t.Parallel()
	rewriter, codec := newRewriter(t)
	var html strings.Builder
	for i := range tracking.MaxLinks + 20 {
		html.WriteString(`<a href="https://a.test/` + strings.Repeat("a", i%5) + `">x</a>`)
	}
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", html.String()), target(0))
	require.NoError(t, err)
	assert.Equal(t, tracking.MaxLinks, res.Links)
	_, body, _ := strings.Cut(string(res.Message), "\r\n\r\n")
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	require.NoError(t, err, "a long line is sent quoted-printable")
	assert.Len(t, destinations(t, codec, string(decoded)), tracking.MaxLinks)
}

func TestRewriteRejectsABadTarget(t *testing.T) {
	t.Parallel()
	rewriter, _ := newRewriter(t)
	for name, bad := range map[string]tracking.Target{
		"empty host": {OrgID: org, MessageID: msg}, "host with path": {OrgID: org, MessageID: msg, Host: "a.test/x"},
		"host with port": {OrgID: org, MessageID: msg, Host: "a.test:80"}, "host with userinfo": {OrgID: org, MessageID: msg, Host: "u@a.test"},
		"bad org": {OrgID: "x", MessageID: msg, Host: trackHost}, "bad recipient": {OrgID: org, MessageID: msg, Host: trackHost, Recipient: 999},
	} {
		_, err := rewriter.Rewrite(t.Context(), htmlMessage("", "<a href=\"https://a.test\">x</a>"), bad)
		assert.Error(t, err, name)
	}
}

func TestNewRewriterValidatesItsDeps(t *testing.T) {
	t.Parallel()
	codec := newCodec(t, secretA)
	_, err := tracking.NewRewriter(tracking.RewriterDeps{Now: time.Now})
	require.Error(t, err)
	_, err = tracking.NewRewriter(tracking.RewriterDeps{Codec: codec})
	require.Error(t, err)
	_, err = tracking.NewRewriter(tracking.RewriterDeps{Codec: codec, Now: time.Now, TokenTTL: -time.Second})
	require.Error(t, err)
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{Codec: codec, Now: func() time.Time { return epoch }})
	require.NoError(t, err)
	res, err := rewriter.Rewrite(t.Context(), htmlMessage("", `<a href="https://a.test/x">x</a>`), target(0))
	require.NoError(t, err)
	token, err := codec.Decode(clickURLPattern.FindStringSubmatch(string(res.Message))[1])
	require.NoError(t, err)
	assert.Equal(t, epoch.Add(tracking.DefaultTokenTTL), token.ExpiresAt, "the default lifetime is a year")
}

func TestRewriteCountsOutcomes(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	rewriter, err := tracking.NewRewriter(tracking.RewriterDeps{
		Codec: newCodec(t, secretA), Now: func() time.Time { return epoch }, Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("t"),
	})
	require.NoError(t, err)
	_, err = rewriter.Rewrite(t.Context(), htmlMessage("", `<a href="https://a.test/x">x</a><a href="https://a.test/y">y</a>`), target(0))
	require.NoError(t, err)
	_, err = rewriter.Rewrite(t.Context(), []byte("Content-Type: text/plain\r\n\r\nhi"), target(0))
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				if outcome, ok := dp.Attributes.Value("outcome"); ok {
					got[outcome.AsString()] += dp.Value
				} else {
					got[m.Name] += dp.Value
				}
				for _, kv := range dp.Attributes.ToSlice() {
					assert.Equal(t, "outcome", string(kv.Key), "no domain or recipient labels")
				}
			}
		}
	}
	assert.Equal(t, map[string]int64{"rewritten": 1, "no_html": 1, "concord_tracking_links_rewritten_total": 2}, got)
}
