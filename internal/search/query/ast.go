// Package query parses the mail search language of docs/INBOX.md §7 into a
// typed, validated syntax tree (ADR-006).
//
// The parser is the only place user input enters search: every value is
// checked against the field it belongs to and normalised (lower case,
// canonical aliases), and every input is bounded in length, nesting depth,
// term count and branch count. Drivers compile the tree into their own
// filter language from these typed values; nothing a user typed is ever
// concatenated into a filter string unescaped.
package query

import (
	"strconv"
	"time"
)

// Bounds of a query. A query past any of them is refused with a clear
// error, never truncated.
const (
	// MaxQueryBytes is the longest accepted query, in bytes.
	MaxQueryBytes = 1024
	// MaxDepth is the deepest nesting of parentheses and negations.
	MaxDepth = 8
	// MaxTerms is the most terms (words, phrases and field predicates).
	MaxTerms = 32
	// MaxBranches is the most alternatives free text may expand into
	// (Expand): free text inside OR needs one search per alternative.
	MaxBranches = 8
	// MaxValueBytes is the longest value of one term, after normalisation.
	MaxValueBytes = 254
	// MaxPhraseWords is the most words a phrase or a subject value may hold.
	MaxPhraseWords = 8
	// MaxSizeBytes is the largest size a larger:/smaller: value may name.
	MaxSizeBytes = 1 << 40
)

// Query is a parsed search query. The zero value (an empty query) matches
// every message the caller may read.
type Query struct {
	// Root is the tree; nil for an empty query.
	Root Node
}

// IsEmpty reports whether the query has no terms.
func (q Query) IsEmpty() bool { return q.Root == nil }

// String returns the canonical form of the query: Parse(q.String())
// returns an equal query.
func (q Query) String() string {
	if q.Root == nil {
		return ""
	}
	return render(q.Root, false)
}

// Node is one node of the tree: And, Or, Not or a leaf (Text, Party,
// Subject, Attachment, Folder, Tag, Flag, Date, Size).
type Node interface{ node() }

// And matches when every child matches. It has at least two children and
// no And child.
type And struct{ Nodes []Node }

// Or matches when any child matches. It has at least two children and no
// Or child.
type Or struct{ Nodes []Node }

// Not matches when its child does not. Its child is never a Not.
type Not struct{ Node Node }

// Text is free text: a word, or a phrase whose words must be adjacent. The
// value is lower case.
type Text struct {
	Value  string
	Phrase bool
}

// Role says which side of a message a Party names.
type Role uint8

// Roles of a Party.
const (
	// From is the sender (from:).
	From Role = iota + 1
	// To is any recipient, To or Cc (to:).
	To
)

func (r Role) String() string {
	if r == From {
		return "from"
	}
	return "to"
}

// Party is from: or to:. Value is lower case without a leading '@'. A value
// with an '@' names one address exactly; any other value matches the
// address's domain (or a parent domain) or the words of the display name
// and local part (Words).
type Party struct {
	Role  Role
	Value string
}

// Exact reports whether the value names one address.
func (p Party) Exact() bool { return containsByte(p.Value, '@') }

// Words returns the words a non-exact value matches in names and local
// parts.
func (p Party) Words() []string { return Terms(p.Value) }

// Subject is subject: — every word of Value must be a word of the subject.
type Subject struct{ Value string }

// Words returns the words of the value.
func (s Subject) Words() []string { return Terms(s.Value) }

// Attachment is has:attachment (Type empty) or type:<extension>.
type Attachment struct{ Type string }

// Folder is in:<folder>, one of Folders.
type Folder struct{ Name string }

// Folders are the folder names in: accepts, after aliases are resolved.
var Folders = []string{"inbox", "sent", "drafts", "junk", "trash", "archive"}

// Tag is tag:<keyword>, a mailbox keyword (label).
type Tag struct{ Name string }

// FlagKind is a message flag is: tests.
type FlagKind uint8

// Flags of is:.
const (
	// Unread is is:unread (Value true) and is:read (Value false).
	Unread FlagKind = iota + 1
	// Starred is is:starred.
	Starred
)

// Flag is is:unread, is:read or is:starred.
type Flag struct {
	Kind  FlagKind
	Value bool
}

// Date is before:<date> (received before the start of the day, UTC) or
// after:<date> (received on or after the start of the day, UTC).
type Date struct {
	Before bool
	// Day is the start of the day in UTC.
	Day time.Time
}

// Size is larger:<size> or smaller:<size>, in bytes.
type Size struct {
	Larger bool
	Bytes  int64
}

func (And) node()        {}
func (Or) node()         {}
func (Not) node()        {}
func (Text) node()       {}
func (Party) node()      {}
func (Subject) node()    {}
func (Attachment) node() {}
func (Folder) node()     {}
func (Tag) node()        {}
func (Flag) node()       {}
func (Date) node()       {}
func (Size) node()       {}

func containsByte(s string, b byte) bool {
	for i := range len(s) {
		if s[i] == b {
			return true
		}
	}
	return false
}

// formatSize writes n bytes with the largest unit that divides it exactly.
func formatSize(n int64) string {
	switch {
	case n != 0 && n%(1<<30) == 0:
		return strconv.FormatInt(n>>30, 10) + "gb"
	case n != 0 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + "mb"
	case n != 0 && n%(1<<10) == 0:
		return strconv.FormatInt(n>>10, 10) + "kb"
	}
	return strconv.FormatInt(n, 10)
}
