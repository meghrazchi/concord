package template

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnalyzeDerivesTheRequiredVariables(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		want   []string
	}{
		{"no variables", "Hello", []string{}},
		{"an output", "Hi {{ name }}", []string{"name"}},
		{"the root of a path", "{{ order.items[0].price }}", []string{"order"}},
		{"sorted and unique", "{{ b }} {{ a }} {{ b }}", []string{"a", "b"}},
		{"filter arguments count", "{{ greeting | append: name }}", []string{"greeting", "name"}},
		{"a filter name is not a variable", "{{ name | upcase }}", []string{"name"}},
		{"a defaulted variable is optional", `{{ nickname | default: "friend" }}`, []string{}},
		{"a tested variable is optional", "{% if coupon %}{{ coupon }}{% endif %}", []string{}},
		{"unless and case test too", "{% unless a %}x{% endunless %}{% case b %}{% when 1 %}y{% endcase %}", []string{}},
		{"a for collection is required", "{% for item in items %}{{ item.name }}{% endfor %}", []string{"items"}},
		{"the loop variable is a local", "{% for item in items %}{{ item }}{% endfor %}", []string{"items"}},
		{"an assigned variable is a local", "{% assign total = price | times: 2 %}{{ total }}", []string{"price"}},
		{"a captured variable is a local", "{% capture line %}x{% endcapture %}{{ line }}", []string{}},
		{"forloop is built in", "{% for i in (1..3) %}{{ forloop.index }}{% endfor %}", []string{}},
		{"literals are not variables", `{{ "name" }} {{ 'x' | append: "y" }} {{ 3 }}`, []string{}},
		{"keywords are not variables", "{% if a == nil or b contains 'x' %}{% endif %}{{ true }}", []string{}},
		{"a keyword argument is not a variable", "{% for i in items limit: 2 %}{% endfor %}", []string{"items"}},
		{"raw is not scanned", "{% raw %}{{ ignored }}{% endraw %}{{ used }}", []string{"used"}},
		{"comments are not scanned", "{% comment %}{{ ignored }}{% endcomment %}{{ used }}", []string{"used"}},
		{"trim markers", "{{- name -}}", []string{"name"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found, err := analyze(tc.source, DefaultLimits())
			require.NoError(t, err)
			assert.Equal(t, tc.want, found.required(), tc.source)
		})
	}
}

func TestAnalyzeEnforcesTheStaticRules(t *testing.T) {
	t.Parallel()
	limits := DefaultLimits()
	cases := []struct {
		name    string
		source  string
		class   error
		message string
	}{
		{"include reads files", "{% include 'x' %}", ErrSyntax, `"include"`},
		{"render reads files", "{% render 'x' %}", ErrSyntax, `"render"`},
		{"layout is not a tag", "{% layout 'x' %}", ErrSyntax, `"layout"`},
		{"a range with a variable bound", "{% for i in (1..n) %}{% endfor %}", ErrSyntax, "whole numbers"},
		{"a range with a variable start", "{% for i in (a..5) %}{% endfor %}", ErrSyntax, "whole numbers"},
		{"a huge range", "{% for i in (1..100000) %}{% endfor %}", ErrLimit, "at most 500"},
		{"a descending range", "{% for i in (5..1) %}{% endfor %}", ErrLimit, "upward"},
		{"a range in an assign", "{% assign r = (1..99999) %}", ErrLimit, "at most 500"},
		{"a range in an output", "{{ (1..n) }}", ErrSyntax, "whole numbers"},
		{"loops nested too deep", "{% for a in x %}{% for b in x %}{% for c in x %}{% endfor %}{% endfor %}{% endfor %}", ErrLimit, "nested at most 2"},
		{"tablerow counts as a loop", "{% for a in x %}{% for b in x %}{% tablerow c in x %}{% endtablerow %}{% endfor %}{% endfor %}", ErrLimit, "nested at most 2"},
		{"a source too large", strings.Repeat("a", limits.MaxSourceBytes+1), ErrLimit, "at most 262144 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := analyze(tc.source, limits)
			require.ErrorIs(t, err, tc.class)
			assert.Contains(t, Message(err), tc.message)
		})
	}
}

func TestAnalyzeAllowsWhatTheRulesDoNotForbid(t *testing.T) {
	t.Parallel()
	for name, source := range map[string]string{
		"a literal range":            "{% for i in (1..500) %}{{ i }}{% endfor %}",
		"two sibling loops":          "{% for a in x %}{% endfor %}{% for b in x %}{% endfor %}",
		"two nested loops":           "{% for a in x %}{% for b in x %}{% endfor %}{% endfor %}",
		"a forbidden tag in raw":     "{% raw %}{% include 'x' %}{% endraw %}",
		"a forbidden tag in comment": "{% comment %}{% include 'x' %}{% endcomment %}",
		"dots in a string":           `{{ "a..b" }}`,
		"the exact source limit":     strings.Repeat("a", DefaultLimits().MaxSourceBytes),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := analyze(source, DefaultLimits())
			require.NoError(t, err)
		})
	}
}
