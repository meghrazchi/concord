package search

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/search/query"
)

// Size caps of an indexed document (docs/INBOX.md §7). Longer values are
// cut at a character boundary, never refused, so one unusual message cannot
// stop indexing; values that cannot be cut (identifiers) are refused.
const (
	// MaxIDBytes bounds organization, mailbox, message and thread IDs.
	MaxIDBytes = 128
	// MaxSubjectBytes bounds the subject.
	MaxSubjectBytes = 1024
	// MaxNameBytes bounds a display name.
	MaxNameBytes = 256
	// MaxAddressBytes bounds an address.
	MaxAddressBytes = 320
	// MaxRecipients bounds the To and Cc recipients indexed.
	MaxRecipients = 100
	// MaxTextBytes bounds the body text: the first 64 KiB of clean text
	// (ADR-006). The text is searchable but never returned.
	MaxTextBytes = 64 << 10
	// MaxAttachmentTypes bounds the attachment extensions indexed.
	MaxAttachmentTypes = 32
	// MaxTags bounds the keywords indexed.
	MaxTags = 32
	// MaxSubjectTerms, MaxFromTerms and MaxToTerms bound the derived word
	// lists that subject:, from: and to: filter on.
	MaxSubjectTerms = 128
	MaxFromTerms    = 32
	MaxToTerms      = 256
	// MaxDomains bounds the domains (and parent domains) of one address.
	MaxDomains = 8
)

// Ref names one message in one mailbox.
type Ref struct {
	OrgID     string
	MailboxID string
	MessageID string
}

// ID is the document ID: a hash of the reference, so every write of the
// same message addresses the same document (idempotent retries) and IDs
// are safe in every backend's ID syntax.
func (r Ref) ID() string {
	h := sha256.Sum256([]byte(r.OrgID + "\x00" + r.MailboxID + "\x00" + r.MessageID))
	return hex.EncodeToString(h[:16])
}

// Validate checks the three IDs.
func (r Ref) Validate() error {
	for _, v := range []struct{ name, id string }{
		{"org_id", r.OrgID}, {"mailbox_id", r.MailboxID}, {"message_id", r.MessageID},
	} {
		if !ValidID(v.id) {
			return fmt.Errorf("%w: %s must be 1 to %d letters, digits, '.', '_', ':' or '-'", ErrInvalidDocument, v.name, MaxIDBytes)
		}
	}
	return nil
}

// ValidID reports whether s is a valid organization, mailbox, message or
// thread ID: 1..MaxIDBytes ASCII letters, digits, '.', '_', ':' or '-'.
func ValidID(s string) bool {
	if s == "" || len(s) > MaxIDBytes {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

// Address is a display name and an address.
type Address struct {
	Name    string
	Address string
}

// Document is what is indexed for one message in one mailbox.
type Document struct {
	Ref
	ThreadID string
	// Folder is the mailbox role, one of query.Folders, or empty for a
	// folder without a role (not addressable by in:).
	Folder string
	From   Address
	// To holds the To and Cc recipients.
	To      []Address
	Subject string
	// Text is the clean plain text of the body (HTML already converted);
	// only the first MaxTextBytes are kept.
	Text string
	// AttachmentTypes are lower-case file extensions ("pdf").
	AttachmentTypes []string
	HasAttachment   bool
	// Tags are the mailbox keywords (labels) of the message.
	Tags       []string
	Unread     bool
	Starred    bool
	SizeBytes  int64
	ReceivedAt time.Time
}

// NormalizeDocument validates d and returns it in the form that is
// indexed: identifiers checked, text cleaned and cut to the size caps,
// addresses and keywords in lower case, duplicates removed, ReceivedAt in
// UTC seconds. It is idempotent: NormalizeDocument of its output returns
// the output unchanged.
func NormalizeDocument(document Document) (Document, error) {
	receivedAt, err := checkDocument(document)
	if err != nil {
		return Document{}, err
	}
	out := Document{
		Ref:        document.Ref,
		ThreadID:   document.ThreadID,
		Folder:     normalizeFolder(document.Folder),
		From:       normalizeAddress(document.From),
		Subject:    cleanText(document.Subject, MaxSubjectBytes, false),
		Text:       cleanText(document.Text, MaxTextBytes, true),
		Unread:     document.Unread,
		Starred:    document.Starred,
		SizeBytes:  document.SizeBytes,
		ReceivedAt: receivedAt,
	}
	for _, a := range document.To {
		if len(out.To) == MaxRecipients {
			break
		}
		if a = normalizeAddress(a); a != (Address{}) && !slices.Contains(out.To, a) {
			out.To = append(out.To, a)
		}
	}
	out.AttachmentTypes = tokens(document.AttachmentTypes, MaxAttachmentTypes, func(s string) string {
		s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), ".")
		if !validKeyword(s, 16, false) {
			return ""
		}
		return s
	})
	out.HasAttachment = document.HasAttachment || len(out.AttachmentTypes) > 0
	out.Tags = tokens(document.Tags, MaxTags, func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		if !validKeyword(s, 64, true) {
			return ""
		}
		return s
	})
	return out, nil
}

// checkDocument validates what normalisation cannot repair and returns
// the stored receive time.
func checkDocument(document Document) (time.Time, error) {
	if err := document.Validate(); err != nil {
		return time.Time{}, err
	}
	if document.ThreadID != "" && !ValidID(document.ThreadID) {
		return time.Time{}, fmt.Errorf("%w: thread_id must be 1 to %d letters, digits, '.', '_', ':' or '-'", ErrInvalidDocument, MaxIDBytes)
	}
	if document.SizeBytes < 0 || document.SizeBytes > query.MaxSizeBytes {
		return time.Time{}, fmt.Errorf("%w: size_bytes out of range", ErrInvalidDocument)
	}
	// The range is checked on the stored value (UTC seconds), not on the
	// input, whose zone may put it on the other side of a bound.
	at := time.Unix(document.ReceivedAt.Unix(), 0).UTC()
	if document.ReceivedAt.IsZero() || at.Year() < 1970 || at.Year() > 9999 {
		return time.Time{}, fmt.Errorf("%w: received_at out of range", ErrInvalidDocument)
	}
	return at, nil
}

func normalizeFolder(f string) string {
	f = strings.ToLower(strings.TrimSpace(f))
	if slices.Contains(query.Folders, f) {
		return f
	}
	return ""
}

func normalizeAddress(a Address) Address {
	out := Address{Name: cleanText(a.Name, MaxNameBytes, false)}
	addr := strings.ToLower(strings.TrimSpace(a.Address))
	local, domain, ok := strings.Cut(addr, "@")
	if ok && local != "" && domain != "" && !strings.Contains(domain, "@") && len(addr) <= MaxAddressBytes &&
		!strings.ContainsFunc(addr, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) &&
		utf8.ValidString(addr) {
		out.Address = addr
	}
	return out
}

// cleanText replaces invalid UTF-8 and control characters (keeping line
// breaks and tabs when multiline), collapses runs of spaces outside
// multiline text, and cuts the result to limit bytes at a character
// boundary.
func cleanText(text string, limit int, multiline bool) string {
	text = strings.ToValidUTF8(text, "�")
	text = strings.Map(func(r rune) rune {
		switch {
		case multiline && (r == '\n' || r == '\t'):
			return r
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, text)
	if !multiline {
		text = strings.Join(strings.Fields(text), " ")
	}
	if len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
		if !multiline {
			text = strings.TrimRight(text, " ")
		}
	}
	return text
}

// tokens normalises each value with norm (empty drops it), removes
// duplicates and keeps at most limit.
func tokens(in []string, limit int, norm func(string) string) []string {
	var out []string
	for _, v := range in {
		if len(out) == limit {
			break
		}
		if v = norm(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func validKeyword(s string, maxLen int, extra bool) bool {
	if s == "" || len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case extra && (c == '$' || c == '_' || c == '.' || c == '-'):
		default:
			return false
		}
	}
	return true
}

// Scope confines a search to one organization and the mailboxes the caller
// may read. It is built server side from the authenticated principal and
// its mailbox rights; drivers enforce it outside the query (Meilisearch:
// a tenant token), so no query can widen it.
type Scope struct {
	OrgID      string
	MailboxIDs []string
}

// Clean validates the scope and returns it with the mailbox IDs sorted and
// unique.
func (s Scope) Clean() (Scope, error) {
	if !ValidID(s.OrgID) {
		return Scope{}, fmt.Errorf("%w: organization ID", ErrInvalidScope)
	}
	if len(s.MailboxIDs) == 0 {
		return Scope{}, fmt.Errorf("%w: no mailbox", ErrInvalidScope)
	}
	ids := slices.Clone(s.MailboxIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	if len(ids) > MaxScopeMailboxes {
		return Scope{}, fmt.Errorf("%w: more than %d mailboxes", ErrInvalidScope, MaxScopeMailboxes)
	}
	for _, id := range ids {
		if !ValidID(id) {
			return Scope{}, fmt.Errorf("%w: mailbox ID", ErrInvalidScope)
		}
	}
	return Scope{OrgID: s.OrgID, MailboxIDs: ids}, nil
}

// Contains reports whether the scope covers the mailbox.
func (s Scope) Contains(orgID, mailboxID string) bool {
	return orgID == s.OrgID && slices.Contains(s.MailboxIDs, mailboxID)
}
