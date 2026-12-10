package webmail

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Limits of a user's Sieve scripts (docs/INBOX.md, Sieve).
const (
	// MaxSieveScriptBytes bounds one script. A filter of a person is a few
	// rules; the bound keeps parsing and the server's work small.
	MaxSieveScriptBytes = 64 << 10
	// MaxSieveScripts bounds the scripts of one mailbox.
	MaxSieveScripts = 10
	// MaxSieveCreatesPerRequest bounds the scripts one request creates.
	MaxSieveCreatesPerRequest = 4
	// maxSieveTokens and maxSieveDepth bound what the validator walks.
	maxSieveTokens = 20000
	maxSieveDepth  = 16
)

// SieveErrorKind says why a script was refused.
type SieveErrorKind string

// The kinds of SieveError.
const (
	// SieveSyntax: the script cannot be read as Sieve text.
	SieveSyntax SieveErrorKind = "syntax"
	// SieveForbidden: the script uses a command or extension that is not
	// allowed.
	SieveForbidden SieveErrorKind = "forbidden"
	// SieveTooLarge: the script is over a limit.
	SieveTooLarge SieveErrorKind = "too_large"
)

// SieveError is why ValidateSieve refused a script. Detail names the
// problem and at most one word of the script (letters, digits and hyphens),
// never other script text.
type SieveError struct {
	Kind   SieveErrorKind
	Detail string
}

func (e *SieveError) Error() string { return "webmail: sieve " + string(e.Kind) + ": " + e.Detail }

// AsSieveError returns err as a SieveError when it is one.
func AsSieveError(err error) (*SieveError, bool) {
	var sieveErr *SieveError
	ok := errors.As(err, &sieveErr)
	return sieveErr, ok
}

func sieveReject(kind SieveErrorKind, format string, args ...any) *SieveError {
	return &SieveError{Kind: kind, Detail: fmt.Sprintf(format, args...)}
}

// allowedSieveWords are the only command and test names a script may use:
// the ones that filter, sort, flag and auto-reply. Everything else (above
// all redirect, reject, ereject, notify, include and execute, which send
// mail or run code) is refused, so a new command a mail server adds is
// refused until it is reviewed and listed here. Tags (":is", ":copy") are
// arguments and are not checked.
var allowedSieveWords = map[string]bool{
	// Control and base commands.
	"require": true, "if": true, "elsif": true, "else": true, "stop": true, "keep": true, "discard": true,
	// Extensions' commands.
	"fileinto": true, "vacation": true, "set": true, "addflag": true, "setflag": true, "removeflag": true,
	// Tests.
	"true": true, "false": true, "not": true, "allof": true, "anyof": true, "exists": true, "header": true,
	"address": true, "envelope": true, "size": true, "body": true, "date": true, "currentdate": true,
	"string": true, "hasflag": true, "mailboxexists": true,
}

// allowedSieveExtensions are the extensions a script may require. None of
// them sends mail except vacation, whose replies leave only through the
// relay (docs/INBOX.md, Sieve).
var allowedSieveExtensions = map[string]bool{
	"fileinto": true, "imap4flags": true, "vacation": true, "envelope": true, "body": true, "relational": true,
	"regex": true, "subaddress": true, "copy": true, "variables": true, "date": true, "index": true, "mailbox": true,
	"encoded-character": true, "comparator-i;ascii-casemap": true, "comparator-i;octet": true, "comparator-i;ascii-numeric": true,
}

// sieveWhy explains the commands a person is most likely to try.
var sieveWhy = map[string]string{
	"redirect": "redirect forwards mail out of the platform",
	"reject":   "reject sends a bounce to the sender",
	"ereject":  "ereject sends a bounce to the sender",
	"notify":   "notify sends a message",
	"include":  "include is not available",
	"execute":  "execute runs a program",
	"text":     "multi-line text: strings are not supported; use a quoted string",
}

// sieveLexer reads the tokens of one Sieve script (RFC 5228 section 2), so
// the validator walks the script the way the lexical rules say, with strings
// and comments skipped as such.
type sieveLexer struct {
	src []byte
	pos int
}

// tokens of the lexer.
type sieveToken struct {
	kind sieveTokenKind
	text string // lower-case word, tag or the content of a string
}

type sieveTokenKind int

const (
	tokenWord sieveTokenKind = iota
	tokenTag
	tokenString
	tokenNumber
	tokenPunct
	tokenEnd
)

// ValidateSieve checks a user's Sieve script before it is stored on the mail
// server. It refuses a script that is not valid UTF-8 or has a NUL, is over
// MaxSieveScriptBytes, cannot be tokenized as Sieve text, uses any command or
// test outside the allowlist (redirect, reject, ereject, notify, include and
// execute among the refused), requires an extension outside the allowlist,
// or nests blocks deeper than 16.
//
// It is not a Sieve parser: it decides what a script may contain, and the
// mail server still parses and runs it. It reads strings and comments as the
// lexical rules of RFC 5228 do, so a word inside either is not a command and
// a command hidden by neither is found. Multi-line "text:" strings are
// refused rather than read, because a disagreement about where one ends is
// how a command would be smuggled past a checker.
func ValidateSieve(script []byte) error {
	if len(script) > MaxSieveScriptBytes {
		return sieveReject(SieveTooLarge, "a script is at most %d bytes", MaxSieveScriptBytes)
	}
	if !utf8.Valid(script) || strings.ContainsRune(string(script), 0) {
		return sieveReject(SieveSyntax, "the script is not valid UTF-8 text")
	}
	lexer := sieveLexer{src: script}
	var walk sieveWalk
	for {
		token, err := lexer.next()
		if err != nil {
			return err
		}
		if token.kind == tokenEnd {
			break
		}
		if err := walk.accept(token); err != nil {
			return err
		}
	}
	if walk.depth != 0 {
		return sieveReject(SieveSyntax, "a block is not closed")
	}
	return nil
}

// sieveWalk is what the validator remembers while it reads the tokens of a
// script.
type sieveWalk struct {
	depth, count int
	// requiring is true inside a require command, whose strings name
	// extensions.
	requiring bool
}

// accept checks one token against the allowlists and the bounds.
func (w *sieveWalk) accept(token sieveToken) error {
	w.count++
	if w.count > maxSieveTokens {
		return sieveReject(SieveTooLarge, "the script has more than %d tokens", maxSieveTokens)
	}
	switch token.kind {
	case tokenWord:
		if !allowedSieveWords[token.text] {
			return refusedWord(token.text)
		}
		w.requiring = token.text == "require"
	case tokenString:
		if w.requiring && !allowedSieveExtensions[strings.ToLower(token.text)] {
			return sieveReject(SieveForbidden, "the extension %q is not available", printable(token.text))
		}
	case tokenPunct:
		return w.punctuation(token.text)
	case tokenTag, tokenNumber, tokenEnd:
	}
	return nil
}

// punctuation tracks block nesting and the end of a command.
func (w *sieveWalk) punctuation(mark string) error {
	switch mark {
	case "{":
		w.depth++
		if w.depth > maxSieveDepth {
			return sieveReject(SieveTooLarge, "blocks are nested more than %d deep", maxSieveDepth)
		}
	case "}":
		w.depth--
		if w.depth < 0 {
			return sieveReject(SieveSyntax, "a block is closed that was not opened")
		}
	case ";":
		w.requiring = false
	}
	return nil
}

// refusedWord is the refusal of a word that is not allowed.
func refusedWord(word string) error {
	if why, known := sieveWhy[word]; known {
		return sieveReject(SieveForbidden, "%s", why)
	}
	return sieveReject(SieveForbidden, "the command %q is not available", printable(word))
}

// printable keeps letters, digits and a few separators of s, at most 32
// characters, so a refusal never echoes script text.
func printable(s string) string {
	var out strings.Builder
	for i := 0; i < len(s) && out.Len() < 32; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == ';' {
			out.WriteByte(c)
		}
	}
	return out.String()
}

// next returns the next token, skipping white space and comments.
func (l *sieveLexer) next() (sieveToken, error) {
	for l.pos < len(l.src) {
		char := l.src[l.pos]
		switch {
		case char == ' ' || char == '\t' || char == '\r' || char == '\n':
			l.pos++
		case char == '#':
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.pos++
			}
		case char == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*':
			end := bytes.Index(l.src[l.pos+2:], []byte("*/"))
			if end < 0 {
				return sieveToken{}, sieveReject(SieveSyntax, "a comment is not closed")
			}
			l.pos += 2 + end + 2
		default:
			return l.token(char)
		}
	}
	return sieveToken{kind: tokenEnd}, nil
}

// token reads the token that starts with the byte first at the current position.
func (l *sieveLexer) token(first byte) (sieveToken, error) {
	switch {
	case first == '"':
		return l.quoted()
	case first == ':':
		l.pos++
		name := l.identifier()
		if name == "" {
			return sieveToken{}, sieveReject(SieveSyntax, "a tag has no name")
		}
		return sieveToken{kind: tokenTag, text: name}, nil
	case isSieveDigit(first):
		start := l.pos
		for l.pos < len(l.src) && isSieveDigit(l.src[l.pos]) {
			l.pos++
		}
		if l.pos < len(l.src) && strings.IndexByte("KkMmGg", l.src[l.pos]) >= 0 {
			l.pos++
		}
		return sieveToken{kind: tokenNumber, text: string(l.src[start:l.pos])}, nil
	case isSieveIdentStart(first):
		word := l.identifier()
		if l.pos < len(l.src) && l.src[l.pos] == ':' && word == "text" {
			return sieveToken{}, refusedWord("text") // a multi-line string starts here
		}
		return sieveToken{kind: tokenWord, text: word}, nil
	case strings.IndexByte("{}()[],;", first) >= 0:
		l.pos++
		return sieveToken{kind: tokenPunct, text: string(first)}, nil
	}
	return sieveToken{}, sieveReject(SieveSyntax, "the script has a character that is not Sieve")
}

// identifier reads [A-Za-z_][A-Za-z0-9_]* (lower-cased) at the position, or
// "" when there is none.
func (l *sieveLexer) identifier() string {
	start := l.pos
	if l.pos >= len(l.src) || !isSieveIdentStart(l.src[l.pos]) {
		return ""
	}
	for l.pos < len(l.src) && (isSieveIdentStart(l.src[l.pos]) || isSieveDigit(l.src[l.pos])) {
		l.pos++
	}
	return strings.ToLower(string(l.src[start:l.pos]))
}

// quoted reads a quoted string; a backslash makes the next character
// literal.
func (l *sieveLexer) quoted() (sieveToken, error) {
	l.pos++ // the opening quote
	var out strings.Builder
	for l.pos < len(l.src) {
		switch char := l.src[l.pos]; char {
		case '"':
			l.pos++
			return sieveToken{kind: tokenString, text: out.String()}, nil
		case '\\':
			l.pos++
			if l.pos >= len(l.src) {
				return sieveToken{}, sieveReject(SieveSyntax, "a string is not closed")
			}
			out.WriteByte(l.src[l.pos])
			l.pos++
		default:
			out.WriteByte(char)
			l.pos++
		}
	}
	return sieveToken{}, sieveReject(SieveSyntax, "a string is not closed")
}

func isSieveDigit(c byte) bool { return c >= '0' && c <= '9' }

func isSieveIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}
