package query

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ErrInvalid is the class of every parse error: errors.Is(err, ErrInvalid).
var ErrInvalid = errors.New("invalid search query")

// Codes of Error: a closed set, safe as a metric label.
const (
	CodeTooLong      = "too_long"
	CodeTooDeep      = "too_deep"
	CodeTooManyTerms = "too_many_terms"
	CodeTooComplex   = "too_complex"
	CodeEncoding     = "encoding"
	CodeSyntax       = "syntax"
	CodeUnknownField = "unknown_field"
	CodeValue        = "value"
)

// Error is a parse error. Msg is written for the person who typed the
// query; Code is from a closed set (safe to log and count).
type Error struct {
	Code string
	// Pos is the byte offset in the query where the problem starts.
	Pos int
	Msg string
}

func (e *Error) Error() string { return fmt.Sprintf("search query: %s (at byte %d)", e.Msg, e.Pos) }

// Unwrap makes errors.Is(err, ErrInvalid) hold.
func (e *Error) Unwrap() error { return ErrInvalid }

func errorf(code string, pos int, format string, args ...any) *Error {
	return &Error{Code: code, Pos: pos, Msg: fmt.Sprintf(format, args...)}
}

// Canonical returns the canonical form of a query: the query parsed and
// printed again (lower case, aliases resolved, redundant parentheses and
// double negations removed). Canonical of its own output is the same
// string, and both parse to equal queries.
func Canonical(s string) (string, error) {
	q, err := Parse(s)
	if err != nil {
		return "", err
	}
	return q.String(), nil
}

// Parse parses a query. Grammar (NOT and '-' bind tightest, then AND,
// which juxtaposition also means, then OR; operators are upper case):
//
//	query   = [ or ]
//	or      = and { "OR" and }
//	and     = unary { [ "AND" ] unary }
//	unary   = ( "NOT" | "-" ) unary | primary
//	primary = "(" or ")" | term
//	term    = field ":" ( word | quoted ) | word | quoted
//	quoted  = '"' { char | '\"' | '\\' } '"'
func Parse(s string) (Query, error) {
	if len(s) > MaxQueryBytes {
		return Query{}, errorf(CodeTooLong, MaxQueryBytes, "query is longer than %d bytes", MaxQueryBytes)
	}
	toks, err := lex(s)
	if err != nil {
		return Query{}, err
	}
	p := &parser{toks: toks}
	if p.peek().kind == tEOF {
		return Query{}, nil
	}
	root, err := p.parseOr(0)
	if err != nil {
		return Query{}, err
	}
	if t := p.peek(); t.kind != tEOF {
		return Query{}, errorf(CodeSyntax, t.pos, "unexpected %s", t.describe())
	}
	q := Query{Root: root}
	// The canonical form may be longer than the input (quotes added around
	// a field value, a space after a phrase): bound what is printed, so the
	// canonical form of every accepted query is itself accepted.
	if len(q.String()) > MaxQueryBytes {
		return Query{}, errorf(CodeTooLong, MaxQueryBytes, "query is longer than %d bytes once normalised", MaxQueryBytes)
	}
	if _, err := Expand(q); err != nil {
		return Query{}, err
	}
	return q, nil
}

type tokKind uint8

const (
	tEOF tokKind = iota
	tLParen
	tRParen
	tAnd
	tOr
	tNot
	tMinus
	tTerm
)

type token struct {
	kind   tokKind
	pos    int
	field  string // lower case; empty for free text
	value  string
	quoted bool
}

func (t token) describe() string {
	switch t.kind {
	case tEOF:
		return "end of query"
	case tLParen:
		return "'('"
	case tRParen:
		return "')'"
	case tAnd:
		return "AND"
	case tOr:
		return "OR"
	case tNot:
		return "NOT"
	case tMinus:
		return "'-'"
	default:
		return "term"
	}
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// isBreak ends a bare word.
func isBreak(b byte) bool { return isSpace(b) || b == '(' || b == ')' || b == '"' }

// checkText refuses invalid UTF-8 and control characters (C0 other than
// whitespace, DEL, C1).
func checkText(s string) error {
	if !utf8.ValidString(s) {
		return errorf(CodeEncoding, 0, "query is not valid UTF-8")
	}
	for i, r := range s {
		space := r == ' ' || r == '\t' || r == '\n' || r == '\r'
		if (r < 0x20 && !space) || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return errorf(CodeEncoding, i, "query contains a control character")
		}
	}
	return nil
}

type lexer struct {
	s     string
	i     int
	toks  []token
	terms int
}

func lex(s string) ([]token, error) {
	if err := checkText(s); err != nil {
		return nil, err
	}
	l := &lexer{s: s}
	for l.i < len(s) {
		if err := l.step(); err != nil {
			return nil, err
		}
	}
	return append(l.toks, token{kind: tEOF, pos: len(s)}), nil
}

func (l *lexer) emit(kind tokKind) {
	l.toks = append(l.toks, token{kind: kind, pos: l.i})
	l.i++
}

func (l *lexer) addTerm(t token) error {
	l.terms++
	if l.terms > MaxTerms {
		return errorf(CodeTooManyTerms, t.pos, "query has more than %d terms", MaxTerms)
	}
	l.toks = append(l.toks, t)
	return nil
}

// step reads one token (or skips one space).
func (l *lexer) step() error {
	input, i := l.s, l.i
	switch char := input[i]; {
	case isSpace(char):
		l.i++
	case char == '(':
		l.emit(tLParen)
	case char == ')':
		l.emit(tRParen)
	case char == '-':
		if i+1 >= len(input) || isSpace(input[i+1]) || input[i+1] == ')' {
			return errorf(CodeSyntax, i, "'-' must be followed by the term it excludes")
		}
		l.emit(tMinus)
	case char == '"':
		v, n, err := lexQuoted(input, i)
		if err != nil {
			return err
		}
		l.i += n
		return l.addTerm(token{kind: tTerm, pos: i, value: v, quoted: true})
	default:
		return l.word()
	}
	return nil
}

var operators = map[string]tokKind{"AND": tAnd, "OR": tOr, "NOT": tNot}

// word reads a bare word: an operator, a free-text word or field:value.
func (l *lexer) word() error {
	start := l.i
	for l.i < len(l.s) && !isBreak(l.s[l.i]) {
		l.i++
	}
	word := l.s[start:l.i]
	if kind, ok := operators[word]; ok {
		l.toks = append(l.toks, token{kind: kind, pos: start})
		return nil
	}
	term := token{kind: tTerm, pos: start, value: word}
	if f, rest, ok := splitField(word); ok {
		term.field, term.value = f, rest
		if rest == "" {
			if l.i >= len(l.s) || l.s[l.i] != '"' {
				return errorf(CodeValue, start, "%s: needs a value", truncate(f))
			}
			v, n, err := lexQuoted(l.s, l.i)
			if err != nil {
				return err
			}
			term.value, term.quoted = v, true
			l.i += n
		}
	}
	return l.addTerm(term)
}

// splitField splits "name:rest" when name is one or more ASCII letters or
// underscores (so "org_id:x" is refused as an unknown field, not read as
// text).
func splitField(word string) (field, rest string, ok bool) {
	i := strings.IndexByte(word, ':')
	if i <= 0 {
		return "", "", false
	}
	for j := range i {
		c := word[j]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' {
			return "", "", false
		}
	}
	return strings.ToLower(word[:i]), word[i+1:], true
}

// lexQuoted reads the quoted string starting at s[i] == '"' and returns
// its value and length.
func lexQuoted(input string, i int) (string, int, error) {
	var unquoted strings.Builder
	for j := i + 1; j < len(input); j++ {
		switch input[j] {
		case '"':
			return unquoted.String(), j - i + 1, nil
		case '\\':
			if j+1 < len(input) && (input[j+1] == '"' || input[j+1] == '\\') {
				unquoted.WriteByte(input[j+1])
				j++
				continue
			}
			return "", 0, errorf(CodeSyntax, j, `only \" and \\ may be escaped in quotes`)
		default:
			unquoted.WriteByte(input[j])
		}
	}
	return "", 0, errorf(CodeSyntax, i, "unterminated quote")
}

type parser struct {
	toks []token
	i    int
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) parseOr(depth int) (Node, error) {
	first, err := p.parseAnd(depth)
	if err != nil {
		return nil, err
	}
	nodes := []Node{first}
	for p.peek().kind == tOr {
		p.next()
		n, err := p.parseAnd(depth)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return newOr(nodes), nil
}

func (p *parser) parseAnd(depth int) (Node, error) {
	first, err := p.parseUnary(depth)
	if err != nil {
		return nil, err
	}
	nodes := []Node{first}
	for {
		switch p.peek().kind {
		case tEOF, tRParen, tOr:
			return newAnd(nodes), nil
		case tAnd:
			p.next()
		default:
		}
		n, err := p.parseUnary(depth)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
}

func (p *parser) parseUnary(depth int) (Node, error) {
	t := p.peek()
	if t.kind != tNot && t.kind != tMinus {
		return p.parsePrimary(depth)
	}
	if depth+1 > MaxDepth {
		return nil, errorf(CodeTooDeep, t.pos, "query is nested deeper than %d levels", MaxDepth)
	}
	p.next()
	n, err := p.parseUnary(depth + 1)
	if err != nil {
		return nil, err
	}
	return negate(n), nil
}

func (p *parser) parsePrimary(depth int) (Node, error) {
	current := p.next()
	switch current.kind {
	case tLParen:
		if depth+1 > MaxDepth {
			return nil, errorf(CodeTooDeep, current.pos, "query is nested deeper than %d levels", MaxDepth)
		}
		if p.peek().kind == tRParen {
			return nil, errorf(CodeSyntax, current.pos, "empty parentheses")
		}
		n, err := p.parseOr(depth + 1)
		if err != nil {
			return nil, err
		}
		if c := p.next(); c.kind != tRParen {
			return nil, errorf(CodeSyntax, c.pos, "expected ')' but found %s", c.describe())
		}
		return n, nil
	case tTerm:
		return leaf(current)
	default:
		return nil, errorf(CodeSyntax, current.pos, "unexpected %s", current.describe())
	}
}

func newAnd(nodes []Node) Node {
	if len(nodes) == 1 {
		return nodes[0]
	}
	var out []Node
	for _, n := range nodes {
		if a, ok := n.(And); ok {
			out = append(out, a.Nodes...)
		} else {
			out = append(out, n)
		}
	}
	return And{Nodes: out}
}

func newOr(nodes []Node) Node {
	if len(nodes) == 1 {
		return nodes[0]
	}
	var out []Node
	for _, n := range nodes {
		if o, ok := n.(Or); ok {
			out = append(out, o.Nodes...)
		} else {
			out = append(out, n)
		}
	}
	return Or{Nodes: out}
}

func negate(n Node) Node {
	if x, ok := n.(Not); ok {
		return x.Node
	}
	return Not{Node: n}
}

func truncate(s string) string {
	const limit = 32
	if len(s) <= limit {
		return strconv.Quote(s)
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strconv.Quote(s[:cut] + "…")
}

// fieldParsers parse the value of each field; t.field selects one.
var fieldParsers = map[string]func(t token) (Node, error){
	"from":    func(t token) (Node, error) { return partyLeaf(t, From) },
	"to":      func(t token) (Node, error) { return partyLeaf(t, To) },
	"subject": subjectLeaf,
	"has": func(t token) (Node, error) {
		if !strings.EqualFold(t.value, "attachment") {
			return badValue(t, "only has:attachment is supported")
		}
		return Attachment{}, nil
	},
	"type": func(t token) (Node, error) {
		norm := strings.TrimPrefix(strings.ToLower(t.value), ".")
		if !validToken(norm, 16, false) {
			return badValue(t, "a file extension of 1 to 16 letters or digits, such as type:pdf")
		}
		return Attachment{Type: norm}, nil
	},
	"in": func(t token) (Node, error) {
		norm, ok := folderAliases[strings.ToLower(t.value)]
		if !ok {
			return badValue(t, "one of "+strings.Join(Folders, ", "))
		}
		return Folder{Name: norm}, nil
	},
	"tag": func(t token) (Node, error) {
		norm := strings.ToLower(t.value)
		if !validToken(norm, 64, true) {
			return badValue(t, "a keyword of 1 to 64 letters, digits, '$', '_', '.' or '-'")
		}
		return Tag{Name: norm}, nil
	},
	"is": func(t token) (Node, error) {
		f, ok := flags[strings.ToLower(t.value)]
		if !ok {
			return badValue(t, "one of unread, read, starred")
		}
		return f, nil
	},
	"before":  dateLeaf,
	"after":   dateLeaf,
	"larger":  sizeLeaf,
	"smaller": sizeLeaf,
	"size":    sizeLeaf,
}

var flags = map[string]Flag{
	"unread":  {Kind: Unread, Value: true},
	"read":    {Kind: Unread, Value: false},
	"starred": {Kind: Starred, Value: true},
}

func badValue(t token, msg string) (Node, error) {
	return nil, errorf(CodeValue, t.pos, "%s: %s", t.field, msg)
}

// leaf validates one term and returns its node.
func leaf(t token) (Node, error) {
	if t.field == "" {
		return textLeaf(t)
	}
	if parse, ok := fieldParsers[t.field]; ok {
		return parse(t)
	}
	return nil, errorf(CodeUnknownField, t.pos,
		"unknown field %s (fields: from, to, subject, has, type, in, is, tag, before, after, larger, smaller; quote text containing ':')",
		truncate(t.field))
}

func subjectLeaf(t token) (Node, error) {
	norm := strings.ToLower(strings.TrimSpace(t.value))
	words := Terms(norm)
	switch {
	case len(words) == 0:
		return badValue(t, "needs a word")
	case len(words) > MaxPhraseWords:
		return badValue(t, fmt.Sprintf("more than %d words", MaxPhraseWords))
	case len(norm) > MaxValueBytes:
		return badValue(t, fmt.Sprintf("longer than %d bytes", MaxValueBytes))
	}
	return Subject{Value: strings.Join(words, " ")}, nil
}

func dateLeaf(t token) (Node, error) {
	day, ok := parseDay(t.value)
	if !ok {
		return badValue(t, "a date YYYY-MM-DD between 1970 and 9999")
	}
	return Date{Before: t.field == "before", Day: day}, nil
}

func sizeLeaf(t token) (Node, error) {
	n, ok := parseSize(t.value)
	if !ok {
		return badValue(t, "a size such as 500kb, 5mb or 1gb, at most 1024gb")
	}
	return Size{Larger: t.field != "smaller", Bytes: n}, nil
}

var folderAliases = map[string]string{
	"inbox": "inbox", "sent": "sent", "drafts": "drafts", "draft": "drafts",
	"junk": "junk", "spam": "junk", "trash": "trash", "bin": "trash", "archive": "archive",
}

func textLeaf(term token) (Node, error) {
	norm := strings.ToLower(term.value)
	if term.quoted {
		norm = strings.Join(strings.Fields(norm), " ")
	}
	switch {
	case norm == "":
		return nil, errorf(CodeValue, term.pos, "empty phrase")
	case len(norm) > MaxValueBytes:
		return nil, errorf(CodeValue, term.pos, "term longer than %d bytes", MaxValueBytes)
	case len(Terms(norm)) == 0:
		return nil, errorf(CodeValue, term.pos, "term %s has no letters or digits", truncate(norm))
	case term.quoted && len(Terms(norm)) > MaxPhraseWords:
		return nil, errorf(CodeValue, term.pos, "phrase has more than %d words", MaxPhraseWords)
	}
	// Lower-casing may turn a word into something that reads as syntax
	// (a Kelvin sign becomes 'k', so "K:x" would read as a field):
	// check the normalised value, not only the input.
	if !term.quoted && !bareWord(norm) {
		return nil, errorf(CodeValue, term.pos, "term %s must be quoted", truncate(norm))
	}
	return Text{Value: norm, Phrase: term.quoted}, nil
}

func partyLeaf(t token, role Role) (Node, error) {
	norm := strings.TrimPrefix(strings.TrimSpace(strings.ToLower(t.value)), "@")
	norm = strings.Join(strings.Fields(norm), " ")
	bad := func(msg string) (Node, error) {
		return nil, errorf(CodeValue, t.pos, "%s: %s", role, msg)
	}
	switch {
	case len(norm) > MaxValueBytes:
		return bad(fmt.Sprintf("longer than %d bytes", MaxValueBytes))
	case strings.Count(norm, "@") > 1:
		return bad("an address has one '@'")
	case strings.Contains(norm, "@"):
		local, domain, _ := strings.Cut(norm, "@")
		if local == "" || domain == "" || strings.ContainsAny(norm, " \t\r\n") {
			return bad("an address such as ana@example.org, a domain such as example.org, or a name")
		}
	case len(Terms(norm)) == 0:
		return bad("needs an address, a domain or a name")
	case len(Terms(norm)) > MaxPhraseWords:
		return bad(fmt.Sprintf("more than %d words", MaxPhraseWords))
	}
	return Party{Role: role, Value: norm}, nil
}

// validToken reports whether s is 1..maxLen ASCII letters and digits (and,
// with extra, '$', '_', '.' or '-').
func validToken(s string, maxLen int, extra bool) bool {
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

var dayPattern = regexp.MustCompile(`^(\d{4})[-/](\d{2})[-/](\d{2})$`)

func parseDay(s string) (time.Time, bool) {
	m := dayPattern.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	d, err := time.Parse(time.DateOnly, m[1]+"-"+m[2]+"-"+m[3])
	if err != nil || d.Year() < 1970 {
		return time.Time{}, false
	}
	return d.UTC(), true
}

var sizePattern = regexp.MustCompile(`^(\d{1,13})(b|k|kb|m|mb|g|gb)?$`)

func parseSize(s string) (int64, bool) {
	m := sizePattern.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, false
	}
	shift := map[string]uint{"": 0, "b": 0, "k": 10, "kb": 10, "m": 20, "mb": 20, "g": 30, "gb": 30}[m[2]]
	// n < 10^13 and MaxSizeBytes = 2^40: compare before shifting, so the
	// product cannot overflow.
	if n > MaxSizeBytes>>shift {
		return 0, false
	}
	return n << shift, true
}

// Terms splits s into the lower-case words search matches: runs of letters
// and digits. Indexing uses the same function, so a word of a query and a
// word of a message compare equal exactly when their words are equal.
func Terms(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
