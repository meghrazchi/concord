package meili

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

// errUncompilable is returned for a hand-built tree the parser never
// produces (free text inside a filter, a predicate without words).
var errUncompilable = errors.New("query node cannot be compiled to a filter")

// quote returns s as a Meilisearch filter string literal. Inside double
// quotes the filter parser reads \" as a quote and \\ as a backslash, so
// escaping both keeps every value one literal, whatever it holds.
func quote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := range len(s) {
		if s[i] == '"' || s[i] == '\\' {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

// ScopeFilter returns the filter that confines a search to a scope. It is
// the search rule of the tenant token, and is also put in front of every
// query filter.
func ScopeFilter(s search.Scope) string {
	var b strings.Builder
	b.WriteString(search.AttrOrgID + " = " + quote(s.OrgID) + " AND " + search.AttrMailboxID + " IN [")
	for i, id := range s.MailboxIDs {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(quote(id))
	}
	b.WriteString("]")
	return b.String()
}

// compileFilter compiles a text-free node (query.Branch.Filter) into a
// Meilisearch filter expression. Attribute names come from a closed set;
// every value is a typed, validated value of the tree, quoted by quote or
// printed as a number.
func compileFilter(n query.Node) (string, error) {
	switch typedNode := n.(type) {
	case query.And:
		return compileGroup(typedNode.Nodes, " AND ")
	case query.Or:
		return compileGroup(typedNode.Nodes, " OR ")
	case query.Not:
		inner, err := compileFilter(typedNode.Node)
		if err != nil {
			return "", err
		}
		return "NOT (" + inner + ")", nil
	case query.Party:
		return compileParty(typedNode)
	case query.Subject:
		words := typedNode.Words()
		if len(words) == 0 {
			return "", errUncompilable
		}
		return allOf(search.AttrSubjectTerms, words), nil
	case query.Attachment:
		if typedNode.Type == "" {
			return search.AttrHasAttachment + " = true", nil
		}
		return search.AttrAttachmentTypes + " = " + quote(typedNode.Type), nil
	case query.Folder:
		return search.AttrFolder + " = " + quote(typedNode.Name), nil
	case query.Tag:
		return search.AttrTags + " = " + quote(typedNode.Name), nil
	default:
		return compileComparison(n)
	}
}

func compileParty(party query.Party) (string, error) {
	addresses, domains, terms := search.AttrFromAddress, search.AttrFromDomains, search.AttrFromTerms
	if party.Role == query.To {
		addresses, domains, terms = search.AttrToAddresses, search.AttrToDomains, search.AttrToTerms
	}
	if party.Exact() {
		return addresses + " = " + quote(party.Value), nil
	}
	words := party.Words()
	if len(words) == 0 {
		return "", errUncompilable
	}
	return "(" + domains + " = " + quote(party.Value) + " OR " + allOf(terms, words) + ")", nil
}

// compileComparison compiles flags, dates and sizes: booleans and numbers.
func compileComparison(n query.Node) (string, error) {
	switch typedNode := n.(type) {
	case query.Flag:
		attr := search.AttrUnread
		if typedNode.Kind == query.Starred {
			attr = search.AttrStarred
		}
		return attr + " = " + strconv.FormatBool(typedNode.Value), nil
	case query.Date:
		op := " >= "
		if typedNode.Before {
			op = " < "
		}
		return search.AttrReceivedAt + op + strconv.FormatInt(typedNode.Day.Unix(), 10), nil
	case query.Size:
		op := " < "
		if typedNode.Larger {
			op = " > "
		}
		return search.AttrSizeBytes + op + strconv.FormatInt(typedNode.Bytes, 10), nil
	default:
		return "", fmt.Errorf("%w: %T", errUncompilable, n)
	}
}

func compileGroup(nodes []query.Node, op string) (string, error) {
	parts := make([]string, len(nodes))
	for i, c := range nodes {
		p, err := compileFilter(c)
		if err != nil {
			return "", err
		}
		parts[i] = p
	}
	return "(" + strings.Join(parts, op) + ")", nil
}

func allOf(attr string, words []string) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = attr + " = " + quote(w)
	}
	return "(" + strings.Join(parts, " AND ") + ")"
}

// textQuery renders the free text of a branch as Meilisearch's q: words,
// "phrases" and -negated terms, all of which must hold
// (matchingStrategy "all"). A phrase cannot carry a quote in q, so quotes
// inside it become spaces (the tokenizer splits there anyway).
func textQuery(terms []query.TextTerm) string {
	parts := make([]string, 0, len(terms))
	for _, t := range terms {
		s := t.Value
		if t.Phrase || strings.ContainsAny(s, "\" ") {
			s = `"` + strings.TrimSpace(strings.ReplaceAll(s, `"`, " ")) + `"`
		}
		if t.Negated {
			s = "-" + s
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

// branchFilter combines the scope filter and a branch filter.
func branchFilter(scope string, b query.Branch) (string, error) {
	if b.Filter == nil {
		return scope, nil
	}
	f, err := compileFilter(b.Filter)
	if err != nil {
		return "", err
	}
	return "(" + scope + ") AND (" + f + ")", nil
}
