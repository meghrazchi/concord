package template

import (
	"testing"
	"time"
)

var fuzzLimits = Limits{RenderTimeout: 500 * time.Millisecond, MaxOutputBytes: 64 << 10, MaxSourceBytes: 16 << 10}

func FuzzSandboxRender(f *testing.F) {
	sandbox := NewSandbox(fuzzLimits)
	f.Add("Hi {{ name | upcase }}", "Ana")
	f.Add("{% for i in (1..400) %}{{ i }}{% endfor %}", "")
	f.Add("{% for a in (1..400) %}{% for b in (1..400) %}x{% endfor %}{% endfor %}", "")
	f.Add("{% include 'x' %}{% render 'y' %}", "")
	f.Add("{{ name | append: name | append: name | split: '' | join: name }}", "aaaaaaaa")
	f.Add("{% if a %}{% else %}{% unless b %}{% case c %}{% when 1 %}x{% endcase %}{% endunless %}{% endif %}", "1")
	f.Add("{% raw %}{{ x }}", "")
	f.Fuzz(func(t *testing.T, source, value string) {
		variables := map[string]any{"name": value, "a": value, "b": value, "c": value}
		for _, mode := range []Mode{ModeText, ModeHTML} {
			_, _ = sandbox.Render(t.Context(), source, variables, mode)
		}
	})
}

func FuzzAnalyze(f *testing.F) {
	f.Add("{{ a.b[0] | default: 1 }}{% assign x = a %}{{ x }}")
	f.Add("{% for i in list %}{{ i }}{% endfor %}")
	f.Add("{%")
	f.Add("{{")
	f.Fuzz(func(_ *testing.T, source string) {
		_, _ = analyze(source, DefaultLimits())
	})
}

func FuzzValidateVariables(f *testing.F) {
	f.Add("name", "value")
	f.Add("a-b", "")
	f.Fuzz(func(_ *testing.T, key, value string) {
		_ = ValidateVariables(map[string]any{key: value, "list": []any{value, map[string]any{key: value}}}, DefaultLimits())
	})
}
