package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeTemplatesValidate(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)

	res := testEnv.invoke(t, "templates.validate", `{"subject":"Hi {{ name }}","html":"<p>Hello {{ name }}</p>","variables":{"name":"Ana"}}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "Hi Ana", out["subject"])
	assert.Equal(t, "<p>Hello Ana</p>", out["html"])
	assert.Equal(t, []any{"name"}, out["required_variables"])
	assert.Equal(t, []any{}, out["missing_variables"])
	lint, ok := out["lint"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "pass", lint["verdict"])
	requests := testEnv.fake.TemplateValidations()
	require.Len(t, requests, 1)
	assert.Equal(t, corev1.Stream_STREAM_TRANSACTIONAL, requests[0].GetStream())
	assert.Equal(t, "Ana", requests[0].GetVariables().AsMap()["name"])

	res = testEnv.invoke(t, "templates.validate", `{"subject":"Hi","mjml":"<mjml>{{ name }}</mjml>","text":"{{ name }}"}`)
	require.False(t, res.IsError, res.Fix)
	out = asMap(t, res.Content)
	assert.Equal(t, []any{"name"}, out["missing_variables"])
	assert.Equal(t, "[name]", out["text"])

	res = testEnv.invoke(t, "templates.validate", `{"subject":"Hi","html":"<a href=\"https://bit.ly/x\">x</a>"}`)
	require.False(t, res.IsError, res.Fix)
	findings := asMap(t, res.Content)["lint"].(map[string]any)["findings"].([]any)
	require.Len(t, findings, 1)
	assert.Equal(t, "URL_SHORTENER", findings[0].(map[string]any)["rule"])
}

func TestInvokeTemplatesValidateRefusals(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	for name, input := range map[string]string{
		"neither body":    `{"subject":"Hi"}`,
		"both bodies":     `{"subject":"Hi","html":"x","mjml":"y"}`,
		"no subject":      `{"html":"x"}`,
		"subject newline": `{"subject":"a\nb","html":"x"}`,
		"unknown field":   `{"subject":"Hi","html":"x","org_id":"org_x"}`,
	} {
		res := testEnv.invoke(t, "templates.validate", input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, name)
	}

	res := testEnv.invoke(t, "templates.validate", `{"subject":"Hi","html":"{% if %}"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.TemplateInvalid, res.Reason)

	noScope := newEnv(t, nil, "send:tx", "audit:write")
	res = noScope.invoke(t, "templates.validate", `{"subject":"Hi","html":"x"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.UnauthorizedScope, res.Reason)
	assert.Contains(t, res.Fix, "template:write")
}
