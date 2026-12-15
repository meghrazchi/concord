package template

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateVariables(t *testing.T) {
	t.Parallel()
	nested := func(depth int) map[string]any {
		out := map[string]any{"leaf": "x"}
		for range depth {
			out = map[string]any{"n": out}
		}
		return out
	}
	items := func(n int) []any { return make([]any, n) }
	cases := []struct {
		name      string
		variables map[string]any
		class     error // nil: valid
		message   string
	}{
		{"none", nil, nil, ""},
		{"every JSON kind", map[string]any{"s": "x", "n": 1.5, "i": 3, "b": true, "z": nil, "a": []any{1.0, "x"}, "o": map[string]any{"k": "v"}}, nil, ""},
		{"depth at the limit", nested(7), nil, ""},
		{"depth over the limit", nested(9), ErrLimit, "at most 8 levels"},
		{"a list at the limit", map[string]any{"a": items(500)}, nil, ""},
		{"a list over the limit", map[string]any{"a": items(501)}, ErrLimit, "at most 500 items"},
		{"too many keys", func() map[string]any {
			out := map[string]any{}
			for i := range 501 {
				out["k"+strings.Repeat("x", i%5)+string(rune('a'+i%26))+strings.Repeat("y", i/26)] = 1
			}
			return out
		}(), ErrLimit, "at most 500 keys"},
		{"a name with a dash", map[string]any{"first-name": "x"}, ErrVariables, "variable names"},
		{"a name starting with a digit", map[string]any{"1st": "x"}, ErrVariables, "variable names"},
		{"a nested bad name", map[string]any{"o": map[string]any{"a b": 1}}, ErrVariables, "variable names"},
		{"an empty name", map[string]any{"": "x"}, ErrVariables, "variable names"},
		{"a function is not JSON", map[string]any{"f": func() {}}, ErrVariables, "JSON values"},
		{"a struct is not JSON", map[string]any{"s": struct{}{}}, ErrVariables, "JSON values"},
		{"JSON at the byte limit", map[string]any{"s": strings.Repeat("a", 16<<10-8)}, nil, ""},
		{"JSON over the byte limit", map[string]any{"s": strings.Repeat("a", 16<<10)}, ErrLimit, "at most 16384 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateVariables(tc.variables, Limits{})
			if tc.class == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.class)
			assert.Contains(t, Message(err), tc.message)
		})
	}
}
