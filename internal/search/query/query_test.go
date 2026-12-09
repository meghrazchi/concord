package query_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/search/query"
)

func TestCanonical(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"empty":                {"", ""},
		"blank":                {"  \t\n ", ""},
		"documented example":   {"from:stripe.com has:attachment type:pdf after:2026-01-01 invoice", "from:stripe.com has:attachment type:pdf after:2026-01-01 invoice"},
		"lower case":           {"From:Ana@Example.ORG Invoice", "from:ana@example.org invoice"},
		"leading at":           {"from:@stripe.com", "from:stripe.com"},
		"to name quoted":       {`to:"Ana   Silva"`, `to:"ana silva"`},
		"subject phrase":       {`subject:"Q3 Report"`, `subject:"q3 report"`},
		"subject punctuation":  {`subject:re:hello-world`, `subject:"re hello world"`},
		"subject one word":     {`subject:"invoice"`, `subject:invoice`},
		"phrase":               {`"Q3  report"`, `"q3 report"`},
		"phrase escapes":       {`"say \"hi\" \\ there"`, `"say \"hi\" \\ there"`},
		"explicit and":         {"a AND b", "a b"},
		"or":                   {"invoice OR receipt", "invoice OR receipt"},
		"and binds tighter":    {"a b OR c", "a b OR c"},
		"or grouped in and":    {"(a OR b) c", "(a OR b) c"},
		"flatten and":          {"(a b) (c d)", "a b c d"},
		"flatten or":           {"a OR (b OR c)", "a OR b OR c"},
		"redundant parens":     {"((a))", "a"},
		"minus":                {"-newsletter", "-newsletter"},
		"not keyword":          {"NOT newsletter", "-newsletter"},
		"double negation":      {"NOT -a", "a"},
		"negated group":        {"-(a OR b)", "-(a OR b)"},
		"negated and":          {"NOT (a b)", "-(a b)"},
		"negated field":        {"-from:x.com", "-from:x.com"},
		"lowercase operators":  {"a or b and c not d", "a or b and c not d"},
		"inner hyphen":         {"e-mail", "e-mail"},
		"time is a word":       {"10:30", "10:30"},
		"in alias":             {"in:Spam in:bin in:draft", "in:junk in:trash in:drafts"},
		"is flags":             {"is:unread is:read is:starred", "is:unread is:read is:starred"},
		"type dot":             {"type:.PDF", "type:pdf"},
		"tag":                  {"tag:$Flagged", "tag:$flagged"},
		"dates slash":          {"after:2026/01/02 before:2026-02-01", "after:2026-01-02 before:2026-02-01"},
		"sizes":                {"larger:5MB smaller:1024k size:3gb larger:1000b larger:0", "larger:5mb smaller:1mb larger:3gb larger:1000 larger:0"},
		"quoted field value":   {`from:"ana@example.org"`, "from:ana@example.org"},
		"has":                  {"has:Attachment", "has:attachment"},
		"text after quote":     {`"a b"c`, `"a b" c`},
		"value with paren":     {`from:"a(b"`, `from:"a(b"`},
		"max nesting":          {strings.Repeat("(", query.MaxDepth) + "a" + strings.Repeat(")", query.MaxDepth), "a"},
		"field value colon":    {"to:x:y", "to:x:y"},
		"unicode word":         {"Größe", "größe"},
		"party words":          {"from:ana.silva", "from:ana.silva"},
		"filter or with text":  {"(from:a.com OR from:b.com) invoice", "(from:a.com OR from:b.com) invoice"},
		"not of text and flag": {"-(invoice is:unread)", "-(invoice is:unread)"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := query.Canonical(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			again, err := query.Canonical(got)
			require.NoError(t, err)
			assert.Equal(t, got, again, "canonical form is stable")
		})
	}
}

func TestParseTree(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	parsed, err := query.Parse(`from:ana@example.org to:example.org subject:invoice has:attachment type:pdf in:inbox tag:work is:unread is:starred after:2026-01-01 before:2026-01-01 larger:1kb smaller:2 "a b" -c`)
	require.NoError(t, err)
	assert.False(t, parsed.IsEmpty())
	want := query.And{Nodes: []query.Node{
		query.Party{Role: query.From, Value: "ana@example.org"},
		query.Party{Role: query.To, Value: "example.org"},
		query.Subject{Value: "invoice"},
		query.Attachment{},
		query.Attachment{Type: "pdf"},
		query.Folder{Name: "inbox"},
		query.Tag{Name: "work"},
		query.Flag{Kind: query.Unread, Value: true},
		query.Flag{Kind: query.Starred, Value: true},
		query.Date{Day: day},
		query.Date{Before: true, Day: day},
		query.Size{Larger: true, Bytes: 1024},
		query.Size{Bytes: 2},
		query.Text{Value: "a b", Phrase: true},
		query.Not{Node: query.Text{Value: "c"}},
	}}
	assert.Equal(t, want, parsed.Root)
	assert.True(t, query.Party{Value: "a@b"}.Exact())
	assert.False(t, query.Party{Value: "b.com"}.Exact())
	assert.Equal(t, []string{"ana", "silva"}, query.Party{Value: "ana.silva"}.Words())
	assert.Equal(t, []string{"q3", "report"}, query.Subject{Value: "q3 report"}.Words())

	empty, err := query.Parse("")
	require.NoError(t, err)
	assert.True(t, empty.IsEmpty())
	assert.Empty(t, empty.String())
}

func TestParseErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		in   string
		code string
		msg  string
	}{
		"too long":             {strings.Repeat("a", query.MaxQueryBytes+1), query.CodeTooLong, "longer than"},
		"too long normalised":  {strings.TrimSpace(strings.Repeat("subject:a-"+strings.Repeat("b", 21)+" ", query.MaxTerms)), query.CodeTooLong, "once normalised"},
		"invalid utf8":         {"a\xffb", query.CodeEncoding, "UTF-8"},
		"control character":    {"a\x00b", query.CodeEncoding, "control"},
		"c1 control":           {"a\u0085b", query.CodeEncoding, "control"},
		"delete":               {"a\x7fb", query.CodeEncoding, "control"},
		"too many terms":       {strings.Repeat("a ", query.MaxTerms+1), query.CodeTooManyTerms, "terms"},
		"too deep parens":      {strings.Repeat("(", query.MaxDepth+1) + "a" + strings.Repeat(")", query.MaxDepth+1), query.CodeTooDeep, "deeper"},
		"too deep negation":    {strings.Repeat("NOT ", query.MaxDepth+1) + "a", query.CodeTooDeep, "deeper"},
		"too complex":          {"(a OR b) (c OR d) (e OR f) (g OR h)", query.CodeTooComplex, "alternatives"},
		"too many alternates":  {"a OR b OR c OR d OR e OR f OR g OR h OR i", query.CodeTooComplex, "alternatives"},
		"unknown field":        {"foo:bar", query.CodeUnknownField, `unknown field "foo"`},
		"url needs quotes":     {"https://example.org", query.CodeUnknownField, "quote"},
		"long unknown field":   {strings.Repeat("x", 40) + ":1", query.CodeUnknownField, "…"},
		"field without value":  {"from:", query.CodeValue, "needs a value"},
		"field then space":     {"from: ana", query.CodeValue, "needs a value"},
		"dangling minus":       {"a -", query.CodeSyntax, "'-'"},
		"minus space":          {"- a", query.CodeSyntax, "'-'"},
		"minus paren":          {"(a -)", query.CodeSyntax, "'-'"},
		"unterminated quote":   {`"abc`, query.CodeSyntax, "unterminated"},
		"bad escape":           {`"a\nb"`, query.CodeSyntax, "escaped"},
		"trailing backslash":   {`"a\`, query.CodeSyntax, "escaped"},
		"empty parens":         {"()", query.CodeSyntax, "empty parentheses"},
		"unclosed paren":       {"(a", query.CodeSyntax, "expected ')'"},
		"stray close":          {"a)", query.CodeSyntax, "unexpected ')'"},
		"leading or":           {"OR a", query.CodeSyntax, "unexpected OR"},
		"trailing or":          {"a OR", query.CodeSyntax, "unexpected end of query"},
		"trailing and":         {"a AND", query.CodeSyntax, "unexpected end of query"},
		"double and":           {"a AND AND b", query.CodeSyntax, "unexpected AND"},
		"trailing not":         {"a NOT", query.CodeSyntax, "unexpected end of query"},
		"empty phrase":         {`""`, query.CodeValue, "empty phrase"},
		"blank phrase":         {`"   "`, query.CodeValue, "empty phrase"},
		"punctuation only":     {"...", query.CodeValue, "no letters"},
		"phrase too long":      {`"` + strings.Repeat("a ", 9) + `"`, query.CodeValue, "more than 8 words"},
		"term too long":        {strings.Repeat("a", query.MaxValueBytes+1), query.CodeValue, "longer than"},
		"kelvin turns field":   {"K:x", query.CodeValue, "must be quoted"},
		"subject no word":      {"subject:!!", query.CodeValue, "needs a word"},
		"subject many words":   {`subject:"a b c d e f g h i"`, query.CodeValue, "more than 8"},
		"subject too long":     {`subject:"` + strings.Repeat("ab ", 90) + `"`, query.CodeValue, "more than 8"},
		"subject long word":    {"subject:" + strings.Repeat("a", query.MaxValueBytes+1), query.CodeValue, "longer than"},
		"has other":            {"has:pdf", query.CodeValue, "has:attachment"},
		"type bad":             {"type:p/df", query.CodeValue, "extension"},
		"type too long":        {"type:" + strings.Repeat("a", 17), query.CodeValue, "extension"},
		"in unknown":           {"in:foo", query.CodeValue, "one of"},
		"tag bad":              {"tag:a/b", query.CodeValue, "keyword"},
		"tag empty after case": {"tag:É", query.CodeValue, "keyword"},
		"is unknown":           {"is:important", query.CodeValue, "unread"},
		"date bad":             {"after:yesterday", query.CodeValue, "YYYY-MM-DD"},
		"date invalid day":     {"after:2026-02-30", query.CodeValue, "YYYY-MM-DD"},
		"date before epoch":    {"before:1969-12-31", query.CodeValue, "YYYY-MM-DD"},
		"size bad":             {"larger:5tb", query.CodeValue, "size"},
		"size overflow":        {"larger:9999999999999gb", query.CodeValue, "size"},
		"size past limit":      {"larger:1025gb", query.CodeValue, "size"},
		"size digits":          {"larger:99999999999999", query.CodeValue, "size"},
		"from two at":          {"from:a@b@c", query.CodeValue, "one '@'"},
		"from empty domain":    {"from:ana@", query.CodeValue, "an address such as"},
		"from at only":         {"from:@", query.CodeValue, "needs an address"},
		"from space address":   {`from:"a b@c"`, query.CodeValue, "an address such as"},
		"from punctuation":     {"from:...", query.CodeValue, "needs an address"},
		"from many words":      {`from:"a b c d e f g h i"`, query.CodeValue, "more than 8"},
		"from too long":        {"from:" + strings.Repeat("a", query.MaxValueBytes+1), query.CodeValue, "longer than"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := query.Parse(tc.in)
			require.Error(t, err)
			require.ErrorIs(t, err, query.ErrInvalid)
			var qe *query.Error
			require.ErrorAs(t, err, &qe)
			assert.Equal(t, tc.code, qe.Code)
			assert.Contains(t, qe.Error(), tc.msg)
			assert.GreaterOrEqual(t, qe.Pos, 0)
			assert.LessOrEqual(t, qe.Pos, max(len(tc.in), query.MaxQueryBytes))
			_, err = query.Canonical(tc.in)
			require.ErrorIs(t, err, query.ErrInvalid)
		})
	}
}

// Text a user typed reaches a filter only as a typed value: no input can
// produce a field the grammar does not know or escape its quotes.
func TestInjectionAttemptsStayValues(t *testing.T) {
	t.Parallel()
	cases := map[string]query.Node{
		`from:"x\" OR org_id = \"b"`:   query.Party{Role: query.From, Value: `x" or org_id = "b`},
		`"org_id = b"`:                 query.Text{Value: "org_id = b", Phrase: true},
		`subject:"a\" OR 1=1"`:         query.Subject{Value: "a or 1 1"},
		`tag:"x OR org_id"`:            nil,
		"org_id:other":                 nil,
		"mailbox_id:other":             nil,
		`in:"inbox OR org_id = \"b\""`: nil,
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			q, err := query.Parse(in)
			if want == nil {
				require.ErrorIs(t, err, query.ErrInvalid)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, want, q.Root)
		})
	}
}

func TestExpand(t *testing.T) {
	t.Parallel()
	word := func(v string, neg bool) query.TextTerm {
		return query.TextTerm{Text: query.Text{Value: v}, Negated: neg}
	}
	fromA := query.Party{Role: query.From, Value: "a.com"}
	unread := query.Flag{Kind: query.Unread, Value: true}
	cases := map[string][]query.Branch{
		"":                        {{}},
		"from:a.com":              {{Filter: fromA}},
		"-from:a.com":             {{Filter: query.Not{Node: fromA}}},
		"invoice":                 {{Text: []query.TextTerm{word("invoice", false)}}},
		"invoice -spam":           {{Text: []query.TextTerm{word("invoice", false), word("spam", true)}}},
		"invoice from:a.com":      {{Text: []query.TextTerm{word("invoice", false)}, Filter: fromA}},
		"from:a.com OR is:unread": {{Filter: query.Or{Nodes: []query.Node{fromA, unread}}}},
		"invoice OR receipt": {
			{Text: []query.TextTerm{word("invoice", false)}},
			{Text: []query.TextTerm{word("receipt", false)}},
		},
		"invoice OR from:a.com": {
			{Text: []query.TextTerm{word("invoice", false)}},
			{Filter: fromA},
		},
		"(invoice OR receipt) from:a.com is:unread": {
			{Text: []query.TextTerm{word("invoice", false)}, Filter: query.And{Nodes: []query.Node{fromA, unread}}},
			{Text: []query.TextTerm{word("receipt", false)}, Filter: query.And{Nodes: []query.Node{fromA, unread}}},
		},
		"-(invoice OR receipt)": {{Text: []query.TextTerm{word("invoice", true), word("receipt", true)}}},
		"-(invoice from:a.com)": {
			{Text: []query.TextTerm{word("invoice", true)}},
			{Filter: query.Not{Node: fromA}},
		},
		"-(-invoice is:unread)": {
			{Text: []query.TextTerm{word("invoice", false)}},
			{Filter: query.Not{Node: unread}},
		},
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			q, err := query.Parse(in)
			require.NoError(t, err)
			got, err := query.Expand(q)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestExpandRefusesHandBuiltTrees(t *testing.T) {
	t.Parallel()
	ors := make([]query.Node, 0, query.MaxBranches+1)
	for i := range query.MaxBranches + 1 {
		ors = append(ors, query.Text{Value: string(rune('a' + i))})
	}
	_, err := query.Expand(query.Query{Root: query.Or{Nodes: ors}})
	require.ErrorIs(t, err, query.ErrInvalid)
	// A double negation built by hand is still expanded correctly.
	_, err = query.Expand(query.Query{Root: query.Not{Node: query.Not{Node: query.Text{Value: "a"}}}})
	require.NoError(t, err)
	q := query.Query{Root: query.Or{Nodes: []query.Node{query.Text{Value: "a"}, query.Not{Node: query.Subject{Value: "x"}}}}}
	got, err := query.Expand(q)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

func TestTerms(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{"re", "q3", "report", "grösse", "2026"}, query.Terms("Re: Q3-Report GRÖSSE 2026"))
	assert.Empty(t, query.Terms("  ... --- "))
}

func TestErrorsIsInvalid(t *testing.T) {
	t.Parallel()
	err := error(&query.Error{Code: query.CodeSyntax, Pos: 3, Msg: "x"})
	require.ErrorIs(t, err, query.ErrInvalid)
	assert.Equal(t, "search query: x (at byte 3)", err.Error())
}
