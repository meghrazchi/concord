package query_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/search/query"
)

// FuzzParse asserts the parser's invariants on any input: no panic; an
// accepted query has a canonical form that is accepted again, parses to the
// same tree and prints to itself (Canonical is idempotent); the canonical
// form respects the bounds; expansion stays within MaxBranches; a refused
// query reports ErrInvalid with a position inside the input.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"", "invoice", "from:stripe.com has:attachment type:pdf after:2026-01-01 invoice",
		`subject:"q3 report"`, "invoice OR receipt", "-newsletter", "NOT (a OR b) c",
		`"say \"hi\""`, "larger:5mb smaller:1gb", "in:spam is:read tag:$flagged",
		"(a OR b) (c OR d) (e OR f)", `from:"x\" OR org_id = \"b"`, "K:x", `"a"b"c"d`,
		"subject:re:hello-world", "org_id:x", "((((a))))", "a AND b OR c AND d",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		parsed, err := query.Parse(in)
		if err != nil {
			require.ErrorIs(t, err, query.ErrInvalid)
			var qe *query.Error
			require.ErrorAs(t, err, &qe)
			require.GreaterOrEqual(t, qe.Pos, 0)
			require.LessOrEqual(t, qe.Pos, max(len(in), query.MaxQueryBytes))
			require.NotEmpty(t, qe.Code)
			return
		}
		canon, err := query.Canonical(in)
		require.NoError(t, err)
		require.Equal(t, parsed.String(), canon)
		require.LessOrEqual(t, len(canon), query.MaxQueryBytes)

		again, err := query.Parse(canon)
		require.NoError(t, err, "canonical form %q of %q is refused", canon, in)
		require.Equal(t, parsed, again, "canonical form %q parses to another tree", canon)
		twice, err := query.Canonical(canon)
		require.NoError(t, err)
		require.Equal(t, canon, twice)

		branches, err := query.Expand(parsed)
		require.NoError(t, err)
		require.NotEmpty(t, branches)
		require.LessOrEqual(t, len(branches), query.MaxBranches)
		for _, b := range branches {
			for _, tt := range b.Text {
				require.Equal(t, strings.ToLower(tt.Value), tt.Value)
			}
		}
	})
}

// BenchmarkParse measures the parser on a long realistic query.
func BenchmarkParse(b *testing.B) {
	const q = `from:stripe.com has:attachment type:pdf after:2026-01-01 (invoice OR receipt) -newsletter subject:"q3 report" is:unread`
	for b.Loop() {
		if _, err := query.Parse(q); err != nil {
			b.Fatal(err)
		}
	}
}
