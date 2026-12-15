package docsite

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readRepositoryFile(t *testing.T, repositoryPath string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot, filepath.FromSlash(repositoryPath)))
	require.NoError(t, err)
	return string(data)
}

func TestRelativeLink(t *testing.T) {
	t.Parallel()
	tests := []struct{ from, target, want string }{
		{"index.html", "rest/index.html", "rest/index.html"},
		{"rest/a.html", "index.html", "../index.html"},
		{"rest/a.html", "rest/b.html#x", "b.html#x"},
		{"rest/a.html", "rpc/c.html", "../rpc/c.html"},
		{"rest/a.html", "#top", "a.html#top"},
		{"a/b/c.html", "a/d.html", "../d.html"},
		{"index.html", "assets/site.css", "assets/site.css"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, relativeLink(tc.from, tc.target), "%s -> %s", tc.from, tc.target)
	}
}

func TestOperationGroup(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"/v1/domains/{id}/verify": "domains",
		"/v1/contacts:import":     "contacts-import",
		"/console/v1/orgs/{id}":   "console-orgs",
		"/console/v1/login":       "console-login",
		"/.well-known/thing":      "well-known",
		"/v1/openapi.json":        "openapi-json",
		"/v1/{id}":                "general",
		"/":                       "general",
		"/v1/%%":                  "general",
	}
	for route, want := range tests {
		assert.Equal(t, want, restOperation{path: route}.group(), route)
	}
	assert.True(t, isVersionSegment("v12"))
	assert.False(t, isVersionSegment("v"))
	assert.False(t, isVersionSegment("vx"))
	assert.False(t, isVersionSegment("domains"))
}

func TestOperationAnchorWithoutID(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "op-listItems", restOperation{ID: "listItems"}.anchor())
	assert.Equal(t, "op-get-v1-things", restOperation{method: "get", path: "/v1/things"}.anchor())
}

func TestSchemaLabels(t *testing.T) {
	t.Parallel()
	renderer := schemaRenderer{
		resolve: func(string) jsonObject { return nil },
		target:  func(ref string) refTarget { return refTarget{label: ref} },
	}
	tests := map[string]struct {
		schema jsonObject
		want   string
	}{
		"plain":      {jsonObject{"type": "string"}, `<code>string</code>`},
		"format":     {jsonObject{"type": "string", "format": "uri"}, `<code>string (uri)</code>`},
		"no type":    {jsonObject{}, `<code>any</code>`},
		"implied":    {jsonObject{"properties": jsonObject{}}, `<code>object</code>`},
		"type list":  {jsonObject{"type": []any{"string", "null"}}, `<code>string or null</code>`},
		"const":      {jsonObject{"type": "string", "const": "x"}, `<code>string</code> (always <code>&#34;x&#34;</code>)`},
		"enum":       {jsonObject{"type": "string", "enum": []any{"a", 1.0}}, `<code>string</code> (one of <code>a</code>, <code>1</code>)`},
		"array":      {jsonObject{"type": "array", "items": jsonObject{"type": "integer"}}, `array of <code>integer</code>`},
		"bare array": {jsonObject{"type": "array"}, `<code>array</code>`},
		"map":        {jsonObject{"type": "object", "additionalProperties": jsonObject{"type": "string"}}, `map of <code>string</code>`},
		"unresolved": {jsonObject{"$ref": "#/x/Y"}, `<code>#/x/Y</code>`},
		"any of":     {jsonObject{"anyOf": []any{jsonObject{"type": "string"}, "junk"}}, `any of <code>string</code>, `},
		"all of":     {jsonObject{"allOf": []any{jsonObject{"type": "string"}}}, `all of <code>string</code>`},
	}
	for name, tc := range tests {
		assert.Equal(t, tc.want, string(renderer.typeLabel(tc.schema)), name)
	}
}

func TestSchemaConstraintsAndLiterals(t *testing.T) {
	t.Parallel()
	got := constraints(jsonObject{
		"minimum": 1.0, "maxLength": 3.0, "default": "x", "deprecated": true,
		"x-extensible-enum": []any{"a", "b"},
	})
	assert.Equal(t, []string{"minimum 1", "maxLength 3", `default "x"`, "2 known values (more may be added)", "deprecated"}, got)
	assert.Equal(t, "0.5", literal(0.5))
	assert.Equal(t, `{"a":1}`, literal(map[string]any{"a": 1}))
	assert.Equal(t, "null", literal(nil))
	assert.Empty(t, string(rawJSON("x", make(chan int))), "an unencodable value renders nothing")
	assert.Empty(t, string(jsonTableOf(jsonObject{"type": "object"})), "no properties, no table")
}

func jsonTableOf(schema jsonObject) markup {
	renderer := schemaRenderer{resolve: func(string) jsonObject { return nil }, target: func(string) refTarget { return refTarget{} }}
	return renderer.propertyTable("t", schema)
}

func TestSchemaShapeGuards(t *testing.T) {
	t.Parallel()
	renderer := schemaRenderer{
		resolve: func(ref string) jsonObject {
			if ref == "#/self" {
				return jsonObject{"$ref": "#/self"}
			}
			return nil
		},
		target: func(ref string) refTarget { return refTarget{label: ref} },
	}
	properties, required := renderer.effectiveShape(jsonObject{"$ref": "#/self"}, 0)
	assert.Empty(t, properties, "a reference cycle ends")
	assert.Empty(t, required)
	properties, _ = renderer.effectiveShape(jsonObject{"$ref": "#/missing"}, 0)
	assert.Empty(t, properties)
	assert.Empty(t, stringList("not a list"))
}

func TestNestedPropertiesAreFlattened(t *testing.T) {
	t.Parallel()
	renderer := schemaRenderer{resolve: func(string) jsonObject { return nil }, target: func(ref string) refTarget { return refTarget{label: ref} }}
	rows := renderer.rows(jsonObject{
		"required": []any{"a"},
		"properties": jsonObject{
			"a": jsonObject{"type": "object", "properties": jsonObject{"b": jsonObject{"type": "string"}}},
			"c": jsonObject{"type": "array", "items": jsonObject{"type": "object", "properties": jsonObject{"d": jsonObject{"type": "string"}}}},
			"e": jsonObject{"type": "array", "items": jsonObject{"$ref": "#/e"}},
			"f": jsonObject{"$ref": "#/f"},
		},
	}, "", 0)
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.name)
	}
	assert.Equal(t, []string{"a", "a.b", "c", "c[].d", "e", "f"}, names)
	assert.True(t, rows[0].required)
	assert.False(t, rows[1].required)
}

func TestDescribeScheme(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "HTTP bearer", describeScheme(jsonObject{"type": "http", "scheme": "bearer"}))
	assert.Equal(t, "API key in cookie s", describeScheme(jsonObject{"type": "apiKey", "in": "cookie", "name": "s"}))
	assert.Equal(t, "oauth2", describeScheme(jsonObject{"type": "oauth2"}))
}

func TestStatusOrder(t *testing.T) {
	t.Parallel()
	assert.True(t, statusLess("200", "404"))
	assert.True(t, statusLess("500", "default"))
	assert.False(t, statusLess("default", "200"))
	assert.False(t, statusLess("default", "default"))
}

func TestCountOperations(t *testing.T) {
	t.Parallel()
	assert.Equal(t, 0, countOperations(nil))
	assert.Equal(t, 0, countOperations([]byte("{")))
	assert.Equal(t, 5, countOperations([]byte(readRepositoryFileOrFixture(t))))
}

func readRepositoryFileOrFixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/openapi.json")
	require.NoError(t, err)
	return string(data)
}

func TestParseOpenAPIRejectsBrokenOperations(t *testing.T) {
	t.Parallel()
	_, _, err := parseOpenAPI([]byte(`{"paths":{"/a":{"get":[]}}}`))
	require.Error(t, err)
	_, _, err = parseOpenAPI([]byte(`{"paths":{"/a":{"parameters":{}}}}`))
	require.Error(t, err)
}

func TestFirstSentence(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "one two", firstSentence("one\ntwo\n\nthree"))
	assert.Empty(t, firstSentence(""))
}
