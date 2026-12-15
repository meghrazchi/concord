package template

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSandboxRenders(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		source    string
		variables map[string]any
		mode      Mode
		want      string
	}{
		{"a variable", "Hello {{ name }}!", map[string]any{"name": "Ana"}, ModeText, "Hello Ana!"},
		{"HTML mode escapes a variable", "<p>{{ name }}</p>", map[string]any{"name": `<b onclick="x">&'`}, ModeHTML, "<p>&lt;b onclick=&#34;x&#34;&gt;&amp;&#39;</p>"},
		{"text mode does not escape", "{{ name }}", map[string]any{"name": "<b>&"}, ModeText, "<b>&"},
		{"the escape filter does not double-escape in HTML", "{{ name | escape }}", map[string]any{"name": "<"}, ModeHTML, "&lt;"},
		{"the escape filter works in text", "{{ name | escape }}", map[string]any{"name": "<"}, ModeText, "&lt;"},
		{"safe writes a value as it is", "{{ html | safe }}", map[string]any{"html": "<b>x</b>"}, ModeHTML, "<b>x</b>"},
		{"a missing variable is empty", "[{{ nope }}]", nil, ModeText, "[]"},
		{"default fills a missing variable", `{{ nope | default: "friend" }}`, nil, ModeText, "friend"},
		{"a condition", "{% if vip %}VIP{% else %}std{% endif %}", map[string]any{"vip": true}, ModeText, "VIP"},
		{"a loop over a list", "{% for i in items %}{{ i.n }},{% endfor %}", map[string]any{"items": []any{map[string]any{"n": "a"}, map[string]any{"n": "b"}}}, ModeText, "a,b,"},
		{"a literal range", "{% for i in (1..3) %}{{ i }}{% endfor %}", nil, ModeText, "123"},
		{"nested loops within the limit", "{% for a in (1..2) %}{% for b in (1..2) %}{{ a }}{{ b }} {% endfor %}{% endfor %}", nil, ModeText, "11 12 21 22 "},
		{"filters", "{{ name | upcase | append: '!' }}", map[string]any{"name": "ana"}, ModeText, "ANA!"},
		{"math", "{{ price | times: 2 }}", map[string]any{"price": 49.5}, ModeText, "99"},
		{"a whole number prints without a fraction", "{{ n }}", map[string]any{"n": 49.0}, ModeText, "49"},
		{"raw keeps its text", "{% raw %}{{ x }}{% endraw %}", nil, ModeText, "{{ x }}"},
		{"assign and capture", "{% assign a = 'x' %}{% capture b %}{{ a }}y{% endcapture %}{{ b }}", nil, ModeText, "xy"},
		{"an empty source", "", nil, ModeText, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NewSandbox(Limits{}).Render(t.Context(), tc.source, tc.variables, tc.mode)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSandboxRefusesWhatItMustNot(t *testing.T) {
	t.Parallel()
	small := Limits{MaxOutputBytes: 100, MaxCollectionItems: 5, MaxFilterCalls: 20}
	cases := []struct {
		name      string
		source    string
		variables map[string]any
		limits    Limits
		class     error
		message   string
	}{
		{"include", "{% include 'secret.liquid' %}", nil, Limits{}, ErrSyntax, "include"},
		{"render", "{% render 'x' %}", nil, Limits{}, ErrSyntax, "render"},
		{"a syntax error", "{% if %}", nil, Limits{}, ErrSyntax, "if"},
		{"an unknown tag", "{% bogus %}", nil, Limits{}, ErrSyntax, "bogus"},
		{"an unknown filter", "{{ x | bogus }}", nil, Limits{}, ErrRender, "bogus"},
		{"output over the limit", strings.Repeat("a", 101), nil, small, ErrLimit, "exceeds 100 bytes"},
		{"output built by a loop over the limit", "{% for i in (1..5) %}{{ s }}{% endfor %}", map[string]any{"s": strings.Repeat("a", 30)}, small, ErrLimit, "exceeds 100 bytes"},
		{"a string that doubles", "{% assign s = 'aaaaaaaaaa' %}{% for i in (1..40) %}{% assign s = s | append: s %}{% endfor %}", nil, Limits{MaxLoopNesting: 2, MaxCollectionItems: 500}, ErrLimit, "string longer than"},
		{"a list that doubles", "{% assign a = x %}{% for i in (1..20) %}{% assign a = a | concat: a %}{% endfor %}", map[string]any{"x": []any{1.0, 2.0}}, Limits{}, ErrLimit, "list of more than 500"},
		{"split into too many items", "{{ s | split: '' | size }}", map[string]any{"s": strings.Repeat("a", 600)}, Limits{}, ErrLimit, "list of more than 500"},
		{"too many filter calls", "{% for i in (1..5) %}{% for j in (1..5) %}{{ i | plus: j }}{% endfor %}{% endfor %}", nil, small, ErrLimit, "at most 20 filters"},
		{"a loop of a variable range", "{% for i in (1..n) %}{% endfor %}", map[string]any{"n": 1e9}, Limits{}, ErrSyntax, "whole numbers"},
		{"the time limit", "{{ a | plus: 1 }}{{ a | plus: 1 }}", map[string]any{"a": 1}, Limits{RenderTimeout: time.Nanosecond}, ErrLimit, "took longer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewSandbox(tc.limits).Render(t.Context(), tc.source, tc.variables, ModeText)
			require.ErrorIs(t, err, tc.class)
			assert.Contains(t, Message(err), tc.message)
		})
	}
}

func TestSandboxStopsWhenTheContextIsCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := NewSandbox(Limits{}).Render(ctx, "{{ a | plus: 1 }}", map[string]any{"a": 1}, ModeText)

	require.ErrorIs(t, err, ErrLimit)
	assert.Contains(t, Message(err), "canceled")
}

func TestSandboxCheck(t *testing.T) {
	t.Parallel()
	sandbox := NewSandbox(Limits{})
	require.NoError(t, sandbox.Check("Hello {{ name }} {% if a %}b{% endif %}"))
	require.ErrorIs(t, sandbox.Check("{% if %}"), ErrSyntax)
	require.ErrorIs(t, sandbox.Check("{% include 'x' %}"), ErrSyntax)
	require.ErrorIs(t, sandbox.Check("{% for i in (1..9999) %}{% endfor %}"), ErrLimit)
	assert.Equal(t, DefaultLimits().MaxOutputBytes, sandbox.Limits().MaxOutputBytes)
}

func TestSandboxErrorsDoNotLeakPaths(t *testing.T) {
	t.Parallel()
	_, err := NewSandbox(Limits{}).Render(t.Context(), "{% if %}", nil, ModeText)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "/")
}

func TestLimitsDefaults(t *testing.T) {
	t.Parallel()
	filled := Limits{MaxLoopNesting: 1}.withDefaults()
	assert.Equal(t, 1, filled.MaxLoopNesting, "a set field is kept")
	assert.Equal(t, DefaultLimits().MaxSourceBytes, filled.MaxSourceBytes)
	assert.Equal(t, DefaultLimits().RenderTimeout, filled.RenderTimeout)
	assert.Equal(t, DefaultLimits().MaxFilterCalls, filled.MaxFilterCalls)
	assert.Equal(t, 16<<10, filled.MaxVariablesBytes)
}
