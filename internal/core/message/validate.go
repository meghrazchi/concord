package message

import (
	"fmt"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Limits of a structured message (docs/API.md §2, proto SendMessageRequest).
const (
	MaxRecipients     = 50
	MaxSubjectOctets  = 998
	MaxTags           = 10
	MaxHeaders        = 32
	MaxReplyTo        = 10
	maxHeaderLine     = 998
	reservedXPrefix   = "x-concord-"
	DefaultMaxMessage = 26214400
)

// Header is one caller-supplied header.
type Header struct {
	// Name is the field name.
	Name string
	// Value is the unfolded value.
	Value string
}

// SendRequest is a structured message (REST, MCP).
type SendRequest struct {
	// From is "Name <addr>" or "addr".
	From string
	// To, Cc and Bcc are bare addresses; 1-50 in total.
	To, Cc, Bcc []string
	// Subject is the subject line.
	Subject string
	// Text and HTML are the bodies; at least one is required.
	Text, HTML string
	// Headers are extra allow-listed headers.
	Headers []Header
	// Tags label the message.
	Tags []string
	// IdempotencyKey is required.
	IdempotencyKey string
	// Stream is the stream; StreamAll means transactional.
	Stream model.Stream
	// TemplateSlug, when set, takes the subject and bodies from the
	// published version of the template with that slug rendered with
	// Variables; Subject, Text and HTML must then be empty.
	TemplateSlug string
	// Variables are the values the template is rendered with (JSON
	// values: strings, numbers, booleans, null, arrays, objects).
	Variables map[string]any
	// Tracking is the sender's choice of click and open tracking: nil
	// follows the stream, true asks for it (refused when the sending domain
	// has not turned tracking on), false switches it off.
	Tracking *bool
}

// fixedHeaders is the allow-list of named headers, by lower-case name, with
// their canonical spelling. Any other X-* header (except X-Concord-*) is
// allowed too.
var fixedHeaders = map[string]string{
	"reply-to":              "Reply-To",
	"list-unsubscribe":      "List-Unsubscribe",
	"list-unsubscribe-post": "List-Unsubscribe-Post",
	"x-entity-ref-id":       "X-Entity-Ref-ID",
}

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// recipient is one normalized recipient.
type recipient struct {
	email string
	typ   model.RecipientType
}

// composed is a validated, normalized SendRequest.
type composed struct {
	fromName   string
	from       string
	recipients []recipient
	subject    string
	text       string
	html       string
	headers    []Header
	tags       []string
	stream     model.Stream
	tracking   *bool
}

func (c *composed) header(canonical string) string {
	for _, h := range c.headers {
		if h.Name == canonical {
			return h.Value
		}
	}
	return ""
}

func (c *composed) addresses(t model.RecipientType) []string {
	var out []string
	for _, r := range c.recipients {
		if r.typ == t {
			out = append(out, r.email)
		}
	}
	return out
}

func normalizeStream(s model.Stream) (model.Stream, error) {
	if s == model.StreamAll {
		return model.StreamTransactional, nil
	}
	if !s.Valid() {
		return "", model.Invalid("stream", "must be transactional or marketing")
	}
	return s, nil
}

func invalidRecipient(field string) error {
	return &model.RejectionError{
		Reason:   reason.InvalidRecipient,
		Message:  field + ": must be a valid e-mail address",
		Metadata: map[string]string{"field": field},
	}
}

// normalizeRecipients validates and de-duplicates (case-insensitively,
// first occurrence wins) the recipient lists.
func normalizeRecipients(lists map[model.RecipientType][]string, order []model.RecipientType) ([]recipient, error) {
	total := 0
	for _, t := range order {
		total += len(lists[t])
	}
	if total == 0 || total > MaxRecipients {
		return nil, model.Invalid("to", "between 1 and "+strconv.Itoa(MaxRecipients)+" recipients are required")
	}
	seen := make(map[string]bool, total)
	out := make([]recipient, 0, total)
	for _, t := range order {
		for i, raw := range lists[t] {
			email, err := model.NormalizeEmail(strings.TrimSpace(raw))
			if err != nil {
				return nil, invalidRecipient(string(t) + "[" + strconv.Itoa(i) + "]")
			}
			if folded := strings.ToLower(email); !seen[folded] {
				seen[folded] = true
				out = append(out, recipient{email: email, typ: t})
			}
		}
	}
	return out, nil
}

func validateSubject(s string) error {
	if len(s) > MaxSubjectOctets {
		return model.Invalid("subject", "must be at most 998 octets")
	}
	if model.ValidateHeaderValue(s) != nil {
		return model.Invalid("subject", "must be UTF-8 without CR, LF or NUL")
	}
	return nil
}

func validateBodies(text, html string) error {
	if text == "" && html == "" {
		return model.Invalid("text", "text or html is required")
	}
	for field, v := range map[string]string{"text": text, "html": html} {
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return model.Invalid(field, "must be UTF-8 without NUL")
		}
	}
	return nil
}

func validateTags(tags []string) ([]string, error) {
	if len(tags) > MaxTags {
		return nil, model.Invalid("tags", "at most 10 tags")
	}
	out := make([]string, 0, len(tags))
	for i, t := range tags {
		if !tagPattern.MatchString(t) {
			return nil, model.Invalid("tags["+strconv.Itoa(i)+"]", "must be 1-64 characters of [A-Za-z0-9_.-]")
		}
		out = append(out, t)
	}
	return out, nil
}

func printableASCII(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// validateHeaders checks the allow-list, framing and length of every
// header and returns them with canonical names and normalized values.
func validateHeaders(in []Header) ([]Header, error) {
	if len(in) > MaxHeaders {
		return nil, model.Invalid("headers", "at most "+strconv.Itoa(MaxHeaders)+" headers")
	}
	out := make([]Header, 0, len(in))
	seen := map[string]bool{}
	for i, header := range in {
		field := "headers[" + strconv.Itoa(i) + "]"
		if model.ValidateHeaderName(header.Name) != nil || model.ValidateHeaderValue(header.Value) != nil {
			return nil, model.Invalid(field, "name and value must not contain CR, LF, NUL or colon in the name")
		}
		lower := strings.ToLower(header.Name)
		name, fixed := fixedHeaders[lower]
		switch {
		case fixed:
		case strings.HasPrefix(lower, "x-") && !strings.HasPrefix(lower, reservedXPrefix) && len(lower) > 2:
			name = header.Name
		default:
			return nil, model.Invalid(field, "header "+strconv.Quote(header.Name)+" is not allowed")
		}
		if seen[lower] {
			return nil, model.Invalid(field, "duplicate header "+strconv.Quote(name))
		}
		seen[lower] = true
		value, err := normalizeHeaderValue(name, strings.TrimSpace(header.Value))
		if err != nil {
			return nil, model.Invalid(field, err.Error())
		}
		if len(name)+2+len(value) > maxHeaderLine {
			return nil, model.Invalid(field, "header line longer than 998 octets")
		}
		out = append(out, Header{Name: name, Value: value})
	}
	return out, nil
}

type headerError string

func (e headerError) Error() string { return string(e) }

func normalizeHeaderValue(name, value string) (string, error) {
	if value == "" {
		return "", headerError("value must not be empty")
	}
	switch name {
	case "Reply-To":
		list, err := mail.ParseAddressList(value)
		if err != nil || len(list) > MaxReplyTo {
			return "", headerError("Reply-To must be a list of up to 10 addresses")
		}
		parts := make([]string, len(list))
		for i, a := range list {
			email, err := model.NormalizeEmail(a.Address)
			if err != nil {
				return "", headerError("Reply-To contains an invalid address")
			}
			parts[i] = (&mail.Address{Name: a.Name, Address: email}).String()
		}
		return strings.Join(parts, ", "), nil
	case "List-Unsubscribe", "List-Unsubscribe-Post", "X-Entity-Ref-ID":
		if !printableASCII(value) {
			return "", headerError(name + " must be printable ASCII")
		}
	}
	return value, nil
}

// compose validates and normalizes req.
func compose(req *SendRequest) (*composed, error) {
	stream, err := normalizeStream(req.Stream)
	if err != nil {
		return nil, err
	}
	if err := model.ValidateIdempotencyKey(req.IdempotencyKey); err != nil {
		return nil, fmt.Errorf("message: %w", err)
	}
	fromName, from, err := model.ParseMailbox(strings.TrimSpace(req.From))
	if err != nil {
		return nil, model.Invalid("from", "must be a mailbox such as \"Name <user@example.com>\"")
	}
	if model.ValidateHeaderValue(fromName) != nil {
		return nil, model.Invalid("from", "display name must not contain CR, LF or NUL")
	}
	rcpts, err := normalizeRecipients(map[model.RecipientType][]string{
		model.RecipientTo: req.To, model.RecipientCc: req.Cc, model.RecipientBcc: req.Bcc,
	}, []model.RecipientType{model.RecipientTo, model.RecipientCc, model.RecipientBcc})
	if err != nil {
		return nil, err
	}
	if err := validateSubject(req.Subject); err != nil {
		return nil, err
	}
	if err := validateBodies(req.Text, req.HTML); err != nil {
		return nil, err
	}
	headers, err := validateHeaders(req.Headers)
	if err != nil {
		return nil, err
	}
	tags, err := validateTags(req.Tags)
	if err != nil {
		return nil, err
	}
	return &composed{
		fromName: fromName, from: from, recipients: rcpts, subject: req.Subject,
		text: req.Text, html: req.HTML, headers: headers, tags: tags, stream: stream, tracking: req.Tracking,
	}, nil
}
