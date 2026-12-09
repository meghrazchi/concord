package meili

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/query"
)

func compileQuery(t *testing.T, q string) []string {
	t.Helper()
	parsed, err := query.Parse(q)
	require.NoError(t, err)
	branches, err := query.Expand(parsed)
	require.NoError(t, err)
	out := make([]string, 0, len(branches))
	for _, b := range branches {
		f := "-"
		if b.Filter != nil {
			f, err = compileFilter(b.Filter)
			require.NoError(t, err)
		}
		out = append(out, textQuery(b.Text)+" | "+f)
	}
	return out
}

func TestCompile(t *testing.T) {
	t.Parallel()
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	cases := map[string][]string{
		"from:ana@example.org":  {` | from_address = "ana@example.org"`},
		"to:example.org":        {` | (to_domains = "example.org" OR (to_terms = "example" AND to_terms = "org"))`},
		`from:"ana silva"`:      {` | (from_domains = "ana silva" OR (from_terms = "ana" AND from_terms = "silva"))`},
		`subject:"q3 report"`:   {` | (subject_terms = "q3" AND subject_terms = "report")`},
		"has:attachment":        {` | has_attachment = true`},
		"type:pdf":              {` | attachment_types = "pdf"`},
		"in:spam":               {` | folder = "junk"`},
		"tag:work":              {` | tags = "work"`},
		"is:unread":             {` | unread = true`},
		"is:read":               {` | unread = false`},
		"is:starred":            {` | starred = true`},
		"after:2026-01-01":      {fmt.Sprintf(` | received_at >= %d`, jan)},
		"before:2026-01-01":     {fmt.Sprintf(` | received_at < %d`, jan)},
		"larger:1kb":            {` | size_bytes > 1024`},
		"smaller:1kb":           {` | size_bytes < 1024`},
		"-is:unread in:inbox":   {` | (NOT (unread = true) AND folder = "inbox")`},
		"is:unread OR in:inbox": {` | (unread = true OR folder = "inbox")`},
		"invoice":               {`invoice | -`},
		`"q3 report" -spam`:     {`"q3 report" -spam | -`},
		`"say \"hi\""`:          {`"say  hi" | -`},
		"invoice OR receipt":    {`invoice | -`, `receipt | -`},
		// A value can hold quotes and backslashes; they stay inside one
		// string literal.
		`from:"x\" OR org_id = \"b"`: {` | (from_domains = "x\" or org_id = \"b" OR (from_terms = "x" AND from_terms = "or" AND from_terms = "org" AND from_terms = "id" AND from_terms = "b"))`},
		`to:"a\\b@c"`:                {` | to_addresses = "a\\b@c"`},
	}
	for q, want := range cases {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, want, compileQuery(t, q))
		})
	}
}

func TestCompileRefusesHandBuiltTrees(t *testing.T) {
	t.Parallel()
	for name, n := range map[string]query.Node{
		"text in filter":   query.Text{Value: "a"},
		"party no words":   query.Party{Role: query.From, Value: "..."},
		"subject no words": query.Subject{Value: "!!"},
		"nested in and":    query.And{Nodes: []query.Node{query.Folder{Name: "inbox"}, query.Text{Value: "a"}}},
		"nested in not":    query.Not{Node: query.Text{Value: "a"}},
	} {
		_, err := compileFilter(n)
		require.ErrorIs(t, err, errUncompilable, name)
	}
	_, err := branchFilter("x", query.Branch{Filter: query.Text{Value: "a"}})
	require.ErrorIs(t, err, errUncompilable)
}

func TestScopeFilter(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `org_id = "o1" AND mailbox_id IN ["a", "b"]`,
		ScopeFilter(search.Scope{OrgID: "o1", MailboxIDs: []string{"a", "b"}}))
	assert.Equal(t, `"a\"b\\c"`, quote(`a"b\c`))
}

// filterTokens splits a Meilisearch filter into tokens, decoding string
// literals the way Meilisearch does (\" and \\). It fails on an
// unterminated literal.
func filterTokens(filter string) ([]string, error) {
	var toks []string
	for i := 0; i < len(filter); {
		c := filter[i]
		switch c {
		case ' ':
			i++
		case '(', ')', '[', ']', ',':
			toks = append(toks, string(c))
			i++
		case '"':
			var b strings.Builder
			j := i + 1
			for ; j < len(filter) && filter[j] != '"'; j++ {
				if filter[j] == '\\' && j+1 < len(filter) {
					j++
				}
				b.WriteByte(filter[j])
			}
			if j >= len(filter) {
				return nil, fmt.Errorf("unterminated literal at %d", i)
			}
			toks = append(toks, "STR")
			i = j + 1
		default:
			j := i
			for j < len(filter) && !strings.ContainsRune(` ()[],"`, rune(filter[j])) {
				j++
			}
			toks = append(toks, filter[i:j])
			i = j
		}
	}
	return toks, nil
}

var filterWords = append(slices.Clone(search.FilterableAttributes),
	"AND", "OR", "NOT", "IN", "=", "<", ">", ">=", "true", "false")

// checkFilter asserts that a compiled filter is the scope, AND-ed with one
// parenthesised group, and that every token is a known attribute,
// operator, number or string literal: nothing a user typed became syntax.
func checkFilter(t *testing.T, scope, filter string) {
	t.Helper()
	if filter == scope {
		return
	}
	prefix := "(" + scope + ") AND ("
	require.True(t, strings.HasPrefix(filter, prefix), filter)
	require.True(t, strings.HasSuffix(filter, ")"), filter)
	toks, err := filterTokens(filter[len(prefix) : len(filter)-1])
	require.NoError(t, err, filter)
	depth := 0
	for _, tok := range toks {
		switch {
		case tok == "(":
			depth++
		case tok == ")":
			depth--
			require.GreaterOrEqual(t, depth, 0, "user filter closes the scope group: %s", filter)
		case tok == "STR", slices.Contains(filterWords, tok):
		default:
			_, err := fmt.Sscanf(tok, "%d", new(int64))
			require.NoError(t, err, "unexpected token %q in %s", tok, filter)
		}
	}
	require.Zero(t, depth, filter)
}

// FuzzCompile: for any accepted query, every compiled branch keeps the
// scope as a separate conjunct and holds only known attributes, operators,
// numbers and well-formed string literals.
func FuzzCompile(f *testing.F) {
	for _, s := range []string{
		"from:stripe.com has:attachment type:pdf after:2026-01-01 invoice",
		`from:"x\" OR org_id = \"b"`, `to:"a\\" OR org_id EXISTS`, "-(a OR from:x) is:unread",
		`subject:"a) OR (org_id EXISTS"`, "(from:a OR to:b) -(in:inbox OR tag:x) larger:1mb",
	} {
		f.Add(s)
	}
	scope := ScopeFilter(search.Scope{OrgID: "org", MailboxIDs: []string{"m1", "m2"}})
	f.Fuzz(func(t *testing.T, in string) {
		q, err := query.Parse(in)
		if err != nil {
			return
		}
		branches, err := query.Expand(q)
		require.NoError(t, err)
		for _, b := range branches {
			filter, err := branchFilter(scope, b)
			require.NoError(t, err)
			checkFilter(t, scope, filter)
			text := textQuery(b.Text)
			require.Equal(t, 0, strings.Count(text, `"`)%2, "unbalanced phrase quotes in %q", text)
		}
	})
}

// BenchmarkCompile measures parsing, expansion and filter compilation of a
// realistic query (the CPU part of a search before the network).
func BenchmarkCompile(b *testing.B) {
	const q = `from:stripe.com has:attachment type:pdf after:2026-01-01 (invoice OR receipt) -newsletter subject:"q3 report" is:unread`
	scope := ScopeFilter(search.Scope{OrgID: "org", MailboxIDs: []string{"m1", "m2"}})
	for b.Loop() {
		parsed, err := query.Parse(q)
		if err != nil {
			b.Fatal(err)
		}
		branches, err := query.Expand(parsed)
		if err != nil {
			b.Fatal(err)
		}
		for _, br := range branches {
			if _, err := branchFilter(scope, br); err != nil {
				b.Fatal(err)
			}
			_ = textQuery(br.Text)
		}
	}
}
