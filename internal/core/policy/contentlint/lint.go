package contentlint

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"time"
)

// Default limits.
const (
	DefaultMaxParts     = 100
	DefaultMaxMIMEDepth = 8
	DefaultMaxHTMLBytes = 2 << 20
	DefaultMaxTextBytes = 1 << 20
	DefaultMaxTokens    = 200_000
	DefaultMaxDepth     = 256
	DefaultMaxLinks     = 2000
)

// GmailClipBytes is the HTML size above which Gmail clips a message.
const GmailClipBytes = 102 * 1024

// Limits bound the work of one Lint call. Zero values use the defaults.
type Limits struct {
	// MaxParts is the number of MIME parts analyzed.
	MaxParts int
	// MaxMIMEDepth is the multipart nesting analyzed.
	MaxMIMEDepth int
	// MaxHTMLBytes is the decoded HTML analyzed per part.
	MaxHTMLBytes int
	// MaxTextBytes is the decoded plain text analyzed per part.
	MaxTextBytes int
	// MaxTokens is the number of HTML tokens analyzed per message.
	MaxTokens int
	// MaxDepth is the HTML element nesting tracked.
	MaxDepth int
	// MaxLinks is the number of links (URLs) analyzed per message.
	MaxLinks int
}

func (l Limits) withDefaults() Limits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&l.MaxParts, DefaultMaxParts)
	def(&l.MaxMIMEDepth, DefaultMaxMIMEDepth)
	def(&l.MaxHTMLBytes, DefaultMaxHTMLBytes)
	def(&l.MaxTextBytes, DefaultMaxTextBytes)
	def(&l.MaxTokens, DefaultMaxTokens)
	def(&l.MaxDepth, DefaultMaxDepth)
	def(&l.MaxLinks, DefaultMaxLinks)
	return l
}

// Options configure one Lint call.
type Options struct {
	// Now is the reference time of the Date check; zero skips the skew
	// check (a missing or unparseable Date is still reported).
	Now time.Time
	// Limits bound the work.
	Limits Limits
}

// Finding is one rule a message breaks.
type Finding struct {
	// Code is the rule.
	Code Code
	// Weight is the rule's weight, counted once in the score.
	Weight float64
	// Count is how many times the rule matched (at least 1).
	Count int
}

// Report is the lint result.
type Report struct {
	// Score is the sum of the weights of Findings.
	Score float64
	// Findings are the broken rules, highest weight first, then by code.
	Findings []Finding
}

// Codes returns the codes of the findings in report order.
func (r Report) Codes() []Code {
	out := make([]Code, len(r.Findings))
	for i, f := range r.Findings {
		out[i] = f.Code
	}
	return out
}

// skewLimit is how far the Date header may be from Options.Now.
const skewLimit = 24 * time.Hour

// state accumulates the analysis of one message.
type state struct {
	ctx      context.Context //nolint:containedctx // lives only for one Lint call; checked while tokenizing
	lim      Limits
	hits     map[Code]int
	parts    int
	tokens   int
	links    int
	fromDom  string
	hasText  bool
	hasHTML  bool
	text     int // visible characters (text parts and visible HTML text)
	htmlText int // visible characters of the HTML parts
	images   int // images that are not tracking pixels
	pixels   int
}

func (s *state) hit(c Code) { s.hits[c]++ }

// errCanceled stops the walk when the context ends.
var errCanceled = errors.New("contentlint: canceled")

func (s *state) check() error {
	if err := s.ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errCanceled, err)
	}
	return nil
}

// Lint scores raw, a complete RFC 5322 message. It returns an error only
// when ctx ends before the analysis finishes; malformed content is a
// finding, never an error.
func Lint(ctx context.Context, raw []byte, opts Options) (Report, error) {
	analysis := &state{ctx: ctx, lim: opts.Limits.withDefaults(), hits: map[Code]int{}}
	if err := analysis.check(); err != nil {
		return Report{}, err
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		analysis.hit(MIMEMalformed)
		return analysis.report(), nil //nolint:nilerr // malformed content is a finding, never an error
	}
	analysis.headers(msg.Header, opts.Now)
	if err := analysis.walk(textproto.MIMEHeader(msg.Header), msg.Body, 0); err != nil {
		return Report{}, err
	}
	analysis.finish()
	return analysis.report(), nil
}

// finish applies the rules that need the whole message.
func (s *state) finish() {
	if s.hasHTML && !s.hasText {
		s.hit(HTMLNoTextPart)
	}
	if !s.hasHTML {
		return
	}
	switch {
	case s.images > 0 && s.htmlText < imageOnlyText:
		s.hit(ImageOnly)
	case s.images > 0 && s.htmlText/s.images < textPerImage:
		s.hit(LowTextImageRatio)
	case s.images == 0 && s.pixels > 0 && s.text < pixelOnlyText:
		s.hit(TrackingPixelOnly)
	}
}

// Thresholds of the text-to-image rules, in visible characters.
const (
	imageOnlyText = 50
	textPerImage  = 100
	pixelOnlyText = 20
)

func (s *state) report() Report {
	result := Report{Findings: make([]Finding, 0, len(s.hits))}
	for code, n := range s.hits {
		rule := ruleIndex[code]
		result.Findings = append(result.Findings, Finding{Code: code, Weight: rule.Weight, Count: n})
	}
	slices.SortFunc(result.Findings, func(a, b Finding) int {
		if c := cmp.Compare(b.Weight, a.Weight); c != 0 {
			return c
		}
		return strings.Compare(string(a.Code), string(b.Code))
	})
	for _, finding := range result.Findings {
		result.Score += finding.Weight
	}
	return result
}

// walk analyzes one MIME entity.
func (s *state) walk(header textproto.MIMEHeader, body io.Reader, depth int) error {
	if err := s.check(); err != nil {
		return err
	}
	s.parts++
	if s.parts > s.lim.MaxParts {
		s.hit(ContentTooComplex)
		return nil
	}
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		if strings.TrimSpace(header.Get("Content-Type")) != "" {
			s.hit(MIMEMalformed)
		}
		mediaType, params = "text/plain", nil
	}
	if s.attachment(header, mediaType, params) {
		return nil
	}
	switch {
	case strings.HasPrefix(mediaType, "multipart/"):
		return s.multipart(body, params["boundary"], depth)
	case mediaType == "text/html":
		s.hasHTML = true
		return s.htmlPart(decode(header, body))
	case mediaType == "text/plain":
		s.hasText = true
		return s.textPart(decode(header, body))
	}
	return nil
}

func (s *state) multipart(body io.Reader, boundary string, depth int) error {
	if boundary == "" {
		s.hit(MIMEMalformed)
		return nil
	}
	if depth+1 > s.lim.MaxMIMEDepth {
		s.hit(ContentTooComplex)
		return nil
	}
	mr := multipart.NewReader(body, boundary)
	for {
		p, err := mr.NextRawPart()
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			s.hit(MIMEMalformed)
			return nil //nolint:nilerr // malformed content is a finding, never an error
		}
		if err := s.walk(p.Header, p, depth+1); err != nil {
			return err
		}
		if s.parts > s.lim.MaxParts {
			return nil
		}
	}
}

// decode undoes the part's Content-Transfer-Encoding.
func decode(h textproto.MIMEHeader, body io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		return quotedprintable.NewReader(body)
	}
	return body
}

// readBounded reads at most limit bytes of r and reports the total length
// (reading the rest without keeping it) and whether the stream was valid.
func readBounded(r io.Reader, limit int) ([]byte, int, bool) {
	buf, err := io.ReadAll(io.LimitReader(r, int64(limit)))
	if err != nil {
		return buf, len(buf), false
	}
	rest, err := io.Copy(io.Discard, r)
	return buf, len(buf) + int(rest), err == nil
}

func (s *state) textPart(r io.Reader) error {
	text, total, ok := readBounded(r, s.lim.MaxTextBytes)
	if !ok {
		s.hit(MIMEMalformed)
	}
	if total > len(text) {
		s.hit(ContentTooComplex)
	}
	str := string(text)
	s.text += visibleLen(str)
	if hasZeroWidth(str) {
		s.hit(ZeroWidthText)
	}
	s.textLinks(str)
	return nil
}

func (s *state) htmlPart(r io.Reader) error {
	src, total, ok := readBounded(r, s.lim.MaxHTMLBytes)
	if !ok {
		s.hit(MIMEMalformed)
	}
	if total > GmailClipBytes {
		s.hit(HTMLTooLarge)
	}
	if total > len(src) {
		s.hit(ContentTooComplex)
	}
	return s.html(src)
}
