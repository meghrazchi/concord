package mjmlwasm_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/template"
	"github.com/meghrazchi/concord/internal/core/template/mjmlwasm"
)

const greeting = `<mjml><mj-body><mj-section><mj-column><mj-text>Hi {{ name }}</mj-text></mj-column></mj-section></mj-body></mjml>`

func TestCompileTurnsMJMLIntoHTMLAndKeepsLiquid(t *testing.T) {
	t.Parallel()
	compiler := mjmlwasm.New(mjmlwasm.Options{})

	html, err := compiler.Compile(t.Context(), greeting)

	require.NoError(t, err)
	assert.Contains(t, html, "<table")
	assert.Contains(t, html, "Hi {{ name }}", "Liquid survives for the sandbox to render")
}

func TestCompileRefuses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		source string
		opts   mjmlwasm.Options
		want   error
	}{
		{"an empty document", "  ", mjmlwasm.Options{}, model.ErrInvalid},
		{"a document over the size limit", greeting, mjmlwasm.Options{MaxSourceBytes: 20}, model.ErrInvalid},
		{"an include", `<mjml><mj-body><mj-include path="/etc/passwd" /></mj-body></mjml>`, mjmlwasm.Options{}, model.ErrInvalid},
		{"a document nested too deep", strings.Repeat("<mj-column>", 5) + strings.Repeat("</mj-column>", 5), mjmlwasm.Options{MaxDepth: 3}, model.ErrInvalid},
		{"invalid MJML", `<mjml><mj-body><mj-nonsense></mj-nonsense></mj-body></mjml>`, mjmlwasm.Options{}, model.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := mjmlwasm.New(tc.opts).Compile(t.Context(), tc.source)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestCompileAbandonsAnOverlongCompilation(t *testing.T) {
	t.Parallel()
	compiler := mjmlwasm.New(mjmlwasm.Options{MaxConcurrent: 1, Timeout: time.Nanosecond})

	_, err := compiler.Compile(t.Context(), greeting)

	require.Error(t, err, "a compilation past its timeout is abandoned")
}

func TestCompileIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	compiler := mjmlwasm.New(mjmlwasm.Options{MaxConcurrent: 2})
	var group sync.WaitGroup
	for range 6 {
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := compiler.Compile(t.Context(), greeting)
			assert.NoError(t, err)
		}()
	}
	group.Wait()
}

func TestTemplateCompilerWithTheRealEngine(t *testing.T) {
	t.Parallel()
	compiler := template.NewCompiler(mjmlwasm.New(mjmlwasm.Options{}), template.NewSandbox(template.Limits{}))

	compiled, err := compiler.Compile(t.Context(), template.Source{Subject: "Hi {{ name }}", MJML: greeting})
	require.NoError(t, err)
	assert.Equal(t, []string{"name"}, compiled.RequiredVars)

	rendered, err := compiler.Render(t.Context(), template.Content{Subject: compiled.Subject, HTML: compiled.HTML, Text: compiled.Text}, map[string]any{"name": "<Ana>"})
	require.NoError(t, err)
	assert.Contains(t, rendered.HTML, "Hi &lt;Ana&gt;")
	assert.Equal(t, "Hi <Ana>", rendered.Subject)
}

func FuzzCompile(f *testing.F) {
	compiler := mjmlwasm.New(mjmlwasm.Options{Timeout: 5 * time.Second})
	f.Add(greeting)
	f.Add(`<mjml><mj-body><mj-raw>{% for i in (1..3) %}</mj-raw></mj-body></mjml>`)
	f.Add(`<mjml><mj-include path="x"/></mjml>`)
	f.Add("<<<>>></mjml><mj-")
	f.Fuzz(func(t *testing.T, source string) {
		_, _ = compiler.Compile(t.Context(), source)
	})
}
