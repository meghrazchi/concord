package template

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// fakeMJML stands in for the engine: it wraps the source in a table and
// refuses a document that does not start with <mjml>.
type fakeMJML struct {
	err   error
	calls int
}

func (f *fakeMJML) Compile(_ context.Context, source string) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	if !strings.HasPrefix(strings.TrimSpace(source), "<mjml>") {
		return "", model.Invalid("mjml", "Element p doesn't exist")
	}
	return "<table><tr><td>" + strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(source), "<mjml>"), "</mjml>") + "</td></tr></table>", nil
}

func TestCompile(t *testing.T) {
	t.Parallel()
	const mjmlSource = "<mjml><p>Hi {{ name }}, your total is {{ total }}</p></mjml>"
	cases := []struct {
		name   string
		source Source
		check  func(t *testing.T, got Compiled)
	}{
		{"MJML is compiled and keeps its Liquid", Source{Subject: "Receipt {{ order }}", MJML: mjmlSource}, func(t *testing.T, got Compiled) {
			t.Helper()
			assert.Equal(t, mjmlSource, got.MJML)
			assert.Contains(t, got.HTML, "<table>")
			assert.Contains(t, got.HTML, "{{ name }}")
			assert.Equal(t, []string{"name", "order", "total"}, got.RequiredVars)
		}},
		{"HTML is kept as written", Source{Subject: "Hi", HTML: "<p>Hi {{ name }}</p>"}, func(t *testing.T, got Compiled) {
			t.Helper()
			assert.Empty(t, got.MJML)
			assert.Equal(t, "<p>Hi {{ name }}</p>", got.HTML)
			assert.Equal(t, []string{"name"}, got.RequiredVars)
		}},
		{"plain text is generated from the HTML", Source{Subject: "Hi", HTML: "<p>Hi {{ name }}</p><p>Bye</p>"}, func(t *testing.T, got Compiled) {
			t.Helper()
			assert.Equal(t, "Hi {{ name }}\nBye\n", got.Text)
		}},
		{"given plain text is kept and counted", Source{Subject: "Hi", HTML: "<p>Hi</p>", Text: "Hello {{ nick }}"}, func(t *testing.T, got Compiled) {
			t.Helper()
			assert.Equal(t, "Hello {{ nick }}", got.Text)
			assert.Equal(t, []string{"nick"}, got.RequiredVars)
		}},
		{"a tested variable is optional", Source{Subject: "Hi", HTML: "{% if code %}{{ code }}{% endif %}"}, func(t *testing.T, got Compiled) {
			t.Helper()
			assert.Empty(t, got.RequiredVars)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compiler := NewCompiler(&fakeMJML{}, nil)
			got, err := compiler.Compile(t.Context(), tc.source)
			require.NoError(t, err)
			tc.check(t, got)
		})
	}
}

func TestCompileRefuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		source  Source
		mjml    *fakeMJML
		class   error
		message string
	}{
		{"neither MJML nor HTML", Source{Subject: "Hi"}, &fakeMJML{}, ErrSyntax, "exactly one"},
		{"both MJML and HTML", Source{Subject: "Hi", MJML: "<mjml></mjml>", HTML: "<p>x</p>"}, &fakeMJML{}, ErrSyntax, "exactly one"},
		{"a blank source", Source{Subject: "Hi", HTML: "  \n"}, &fakeMJML{}, ErrSyntax, "exactly one"},
		{"no subject", Source{HTML: "<p>x</p>"}, &fakeMJML{}, ErrSyntax, "subject is required"},
		{"a subject over 998 bytes", Source{Subject: strings.Repeat("a", 999), HTML: "<p>x</p>"}, &fakeMJML{}, ErrLimit, "at most 998"},
		{"markup the engine rejects", Source{Subject: "Hi", MJML: "<p>not mjml</p>"}, &fakeMJML{}, ErrSyntax, "invalid MJML: Element p"},
		{"Liquid that does not parse in the HTML", Source{Subject: "Hi", HTML: "{% if %}"}, &fakeMJML{}, ErrSyntax, "if"},
		{"Liquid that does not parse in the subject", Source{Subject: "{% for %}", HTML: "<p>x</p>"}, &fakeMJML{}, ErrSyntax, ""},
		{"Liquid that does not parse in the text", Source{Subject: "Hi", HTML: "<p>x</p>", Text: "{{ a | }}x{% if %}"}, &fakeMJML{}, ErrSyntax, ""},
		{"a forbidden tag", Source{Subject: "Hi", HTML: "{% include 'x' %}"}, &fakeMJML{}, ErrSyntax, "include"},
		{"HTML over the output limit", Source{Subject: "Hi", HTML: strings.Repeat("a", DefaultLimits().MaxSourceBytes)}, &fakeMJML{}, ErrLimit, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			compiler := NewCompiler(tc.mjml, NewSandbox(Limits{MaxOutputBytes: 1000}))
			_, err := compiler.Compile(t.Context(), tc.source)
			require.ErrorIs(t, err, tc.class)
			assert.Contains(t, Message(err), tc.message)
		})
	}
}

func TestCompileMJMLEngineFailures(t *testing.T) {
	t.Parallel()
	source := Source{Subject: "Hi", MJML: "<mjml></mjml>"}

	_, err := NewCompiler(&fakeMJML{err: model.ErrUnavailable}, nil).Compile(t.Context(), source)
	require.ErrorIs(t, err, model.ErrUnavailable, "an engine failure is not the author's mistake")
	require.NotErrorIs(t, err, ErrSyntax)

	_, err = NewCompiler(nil, nil).Compile(t.Context(), source)
	require.ErrorIs(t, err, model.ErrUnavailable, "a platform without the engine")

	_, err = NewCompiler(nil, nil).Compile(t.Context(), Source{Subject: "Hi", HTML: "<p>x</p>"})
	require.NoError(t, err, "HTML templates do not need the engine")

	_, err = NewCompiler(&fakeMJML{err: errors.New("boom")}, nil).Compile(t.Context(), source)
	require.Error(t, err)
}

func TestRender(t *testing.T) {
	t.Parallel()
	compiler := NewCompiler(nil, nil)
	content := Content{
		Subject: "Order {{ id }}\n{{ name }}",
		HTML:    `<p>Hi {{ name }}</p><a href="{{ url }}">go</a>`,
		Text:    "Hi {{ name }}",
	}
	rendered, err := compiler.Render(t.Context(), content, map[string]any{"id": "42", "name": "<Ana>\r\nBcc: x", "url": "https://acme.example/o?a=1&b=2"})
	require.NoError(t, err)
	assert.Equal(t, "Order 42 <Ana> Bcc: x", rendered.Subject, "a variable cannot add a header line")
	assert.Equal(t, `<p>Hi &lt;Ana&gt;`+"\r\n"+`Bcc: x</p><a href="https://acme.example/o?a=1&amp;b=2">go</a>`, rendered.HTML)
	assert.Equal(t, "Hi <Ana>\r\nBcc: x", rendered.Text, "text is not escaped")
}

func TestRenderRefuses(t *testing.T) {
	t.Parallel()
	compiler := NewCompiler(nil, nil)
	cases := []struct {
		name      string
		content   Content
		variables map[string]any
		class     error
		message   string
	}{
		{"a javascript link from a variable", Content{Subject: "s", HTML: `<a href="{{ url }}">x</a>`, Text: "t"}, map[string]any{"url": "javascript:alert(1)"}, ErrUnsafeContent, "href"},
		{"a disguised javascript link", Content{Subject: "s", HTML: `<a href="{{ url }}">x</a>`, Text: "t"}, map[string]any{"url": " \tJava\nScript:alert(1)"}, ErrUnsafeContent, "href"},
		{"a vbscript image", Content{Subject: "s", HTML: `<img src="{{ url }}">`, Text: "t"}, map[string]any{"url": "vbscript:x"}, ErrUnsafeContent, "src"},
		{"a data page", Content{Subject: "s", HTML: `<a href="{{ url }}">x</a>`, Text: "t"}, map[string]any{"url": "data:text/html;base64,AAAA"}, ErrUnsafeContent, "href"},
		{"a script element", Content{Subject: "s", HTML: "<script>alert(1)</script>", Text: "t"}, nil, ErrUnsafeContent, "script"},
		{"variables with a bad name", Content{Subject: "s", HTML: "x", Text: "t"}, map[string]any{"a-b": 1}, ErrVariables, "variable names"},
		{"a bad subject", Content{Subject: "{{ x | nope }}", HTML: "x", Text: "t"}, nil, ErrRender, "subject:"},
		{"a bad HTML part", Content{Subject: "s", HTML: "{{ x | nope }}", Text: "t"}, nil, ErrRender, "html:"},
		{"a bad text part", Content{Subject: "s", HTML: "x", Text: "{{ x | nope }}"}, nil, ErrRender, "text:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := compiler.Render(t.Context(), tc.content, tc.variables)
			require.ErrorIs(t, err, tc.class)
			assert.Contains(t, Message(err), tc.message)
		})
	}
}

func TestRenderAllowsSafeLinks(t *testing.T) {
	t.Parallel()
	compiler := NewCompiler(nil, nil)
	for _, url := range []string{"https://a.example/x", "mailto:a@b.example", "/relative", "#anchor", "data:image/png;base64,AAAA", ""} {
		_, err := compiler.Render(t.Context(), Content{Subject: "s", HTML: `<a href="{{ url }}">x</a>`, Text: "t"}, map[string]any{"url": url})
		require.NoError(t, err, url)
	}
}

func TestMissingAndPlaceholders(t *testing.T) {
	t.Parallel()
	required := []string{"a", "b", "c"}
	variables := map[string]any{"a": "x", "c": nil}

	assert.Equal(t, []string{"b"}, Missing(required, variables), "null counts as present")
	assert.Empty(t, Missing(nil, variables))
	assert.Empty(t, Missing(required, map[string]any{"a": 1, "b": 2, "c": 3}))

	filled := Placeholders(required, variables)
	assert.Equal(t, "[b]", filled["b"])
	assert.Equal(t, "x", filled["a"])
	assert.Nil(t, filled["c"])
	assert.NotContains(t, variables, "b", "the input is not changed")
}
