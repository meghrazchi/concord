package docsite

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// jsonObject is a decoded JSON object. Schemas are navigated generically so
// the same code documents OpenAPI schemas and the tools' JSON Schemas.
type jsonObject = map[string]any

const maxPropertyDepth = 4

// refTarget says where a $ref points: the label shown and the site link
// (empty when the target has no page of its own).
type refTarget struct{ label, href string }

// schemaRenderer renders JSON schemas as type labels and property tables.
type schemaRenderer struct {
	// resolve returns the object a $ref names, or nil.
	resolve func(ref string) jsonObject
	// target maps a $ref to its label and link.
	target func(ref string) refTarget
}

// typeLabel describes a schema in one line, linking referenced schemas.
func (r schemaRenderer) typeLabel(schema jsonObject) markup {
	if ref, ok := schema["$ref"].(string); ok {
		target := r.target(ref)
		if target.href == "" {
			return code(target.label)
		}
		return element("a", []attr{{"href", target.href}}, code(target.label))
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		if members, ok := schema[key].([]any); ok {
			return r.combinedLabel(key, members)
		}
	}
	if values, ok := schema["enum"].([]any); ok {
		return concat(code(typeName(schema)), text(" (one of "), literalList(values), text(")"))
	}
	if constant, ok := schema["const"]; ok {
		return concat(code(typeName(schema)), text(" (always "), code(literal(constant)), text(")"))
	}
	switch typeName(schema) {
	case "array":
		if items, isObject := schema["items"].(jsonObject); isObject {
			return concat(text("array of "), r.typeLabel(items))
		}
		return code("array")
	case "object":
		if extra, isObject := schema["additionalProperties"].(jsonObject); isObject {
			return concat(text("map of "), r.typeLabel(extra))
		}
		return code("object")
	}
	label := typeName(schema)
	if format, ok := schema["format"].(string); ok {
		label += " (" + format + ")"
	}
	return code(label)
}

func (r schemaRenderer) combinedLabel(key string, members []any) markup {
	word := map[string]string{"oneOf": "one of ", "anyOf": "any of ", "allOf": "all of "}[key]
	labels := make([]markup, 0, len(members)*2)
	for index, member := range members {
		if index > 0 {
			labels = append(labels, text(", "))
		}
		if object, ok := member.(jsonObject); ok {
			labels = append(labels, r.typeLabel(object))
		}
	}
	return concat(append([]markup{text(word)}, labels...)...)
}

// typeName returns the JSON Schema type, joining a type list with " or ".
func typeName(schema jsonObject) string {
	switch kind := schema["type"].(type) {
	case string:
		return kind
	case []any:
		names := make([]string, 0, len(kind))
		for _, entry := range kind {
			if name, ok := entry.(string); ok {
				names = append(names, name)
			}
		}
		return strings.Join(names, " or ")
	}
	if _, ok := schema["properties"]; ok {
		return "object"
	}
	return "any"
}

// literal renders a JSON value compactly and deterministically.
func literal(value any) string {
	if number, ok := value.(float64); ok {
		return strconv.FormatFloat(number, 'f', -1, 64)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}

func literalList(values []any) markup {
	pieces := make([]markup, 0, len(values)*2)
	for index, value := range values {
		if index > 0 {
			pieces = append(pieces, text(", "))
		}
		pieces = append(pieces, code(strings.Trim(literal(value), `"`)))
	}
	return concat(pieces...)
}

// constraintKeys are the validation keywords listed in a property's notes,
// in the order shown.
var constraintKeys = []string{
	"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
	"minLength", "maxLength", "pattern", "minItems", "maxItems", "uniqueItems",
	"minProperties", "maxProperties", "default",
}

// constraints lists a schema's validation keywords as "name value" strings.
func constraints(schema jsonObject) []string {
	var found []string
	for _, key := range constraintKeys {
		if value, ok := schema[key]; ok {
			found = append(found, key+" "+literal(value))
		}
	}
	if values, ok := schema["x-extensible-enum"].([]any); ok {
		found = append(found, fmt.Sprintf("%d known values (more may be added)", len(values)))
	}
	if schema["deprecated"] == true {
		found = append(found, "deprecated")
	}
	return found
}

// propertyRow is one line of a property table.
type propertyRow struct {
	name     string
	required bool
	label    markup
	notes    markup
}

// effectiveShape returns a schema's properties and required names, following
// a top-level $ref and merging allOf members.
func (r schemaRenderer) effectiveShape(schema jsonObject, depth int) (jsonObject, []string) {
	if depth > maxPropertyDepth {
		return nil, nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		if target := r.resolve(ref); target != nil {
			return r.effectiveShape(target, depth+1)
		}
		return nil, nil
	}
	properties := jsonObject{}
	required := stringList(schema["required"])
	if own, ok := schema["properties"].(jsonObject); ok {
		for name, property := range own {
			properties[name] = property
		}
	}
	if members, ok := schema["allOf"].([]any); ok {
		for _, member := range members {
			object, isObject := member.(jsonObject)
			if !isObject {
				continue
			}
			memberProperties, memberRequired := r.effectiveShape(object, depth+1)
			for name, property := range memberProperties {
				properties[name] = property
			}
			required = append(required, memberRequired...)
		}
	}
	return properties, required
}

func stringList(value any) []string {
	entries := asList(value)
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if name, ok := entry.(string); ok {
			out = append(out, name)
		}
	}
	return out
}

// rows flattens the properties of schema into table rows. Nested inline
// objects are expanded with dotted names; referenced schemas are linked, not
// expanded.
func (r schemaRenderer) rows(schema jsonObject, prefix string, depth int) []propertyRow {
	properties, required := r.effectiveShape(schema, 0)
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	var rows []propertyRow
	for _, name := range names {
		property := asObject(properties[name])
		rows = append(rows, propertyRow{
			name:     prefix + name,
			required: slices.Contains(required, name),
			label:    r.typeLabel(property),
			notes:    notesOf(property),
		})
		if depth >= maxPropertyDepth {
			continue
		}
		rows = append(rows, r.nestedRows(property, prefix+name, depth)...)
	}
	return rows
}

// nestedRows expands an inline object, or the inline objects of an array.
func (r schemaRenderer) nestedRows(property jsonObject, name string, depth int) []propertyRow {
	if _, isRef := property["$ref"]; isRef {
		return nil
	}
	if items, ok := property["items"].(jsonObject); ok {
		if _, isRef := items["$ref"]; !isRef {
			return r.rows(items, name+"[].", depth+1)
		}
		return nil
	}
	if _, ok := property["properties"]; ok {
		return r.rows(property, name+".", depth+1)
	}
	return nil
}

func notesOf(schema jsonObject) markup {
	var pieces []markup
	if description, ok := schema["description"].(string); ok && description != "" {
		pieces = append(pieces, simple("span", description))
	}
	if limits := constraints(schema); len(limits) > 0 {
		pieces = append(pieces, withClass("div", "meta", text(strings.Join(limits, "; "))))
	}
	return concat(pieces...)
}

// propertyTable renders the property rows of schema, or nothing when the
// schema has no properties.
func (r schemaRenderer) propertyTable(caption string, schema jsonObject) markup {
	rows := r.rows(schema, "", 0)
	if len(rows) == 0 {
		return ""
	}
	cells := make([][]markup, len(rows))
	for index, row := range rows {
		requirement := "optional"
		if row.required {
			requirement = "required"
		}
		cells[index] = []markup{code(row.name), row.label, text(requirement), row.notes}
	}
	return table(caption, []string{"Name", "Type", "Required", "Description"}, cells)
}

// rawJSON renders pretty JSON in a collapsed block with sorted keys.
func rawJSON(summary string, value any) markup {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return ""
	}
	return element("details", nil,
		simple("summary", summary),
		element("pre", nil, code(string(encoded))))
}

// asObject returns value as a JSON object, or nil when it is not one.
func asObject(value any) jsonObject {
	object, isObject := value.(map[string]any)
	if !isObject {
		return nil
	}
	return object
}

// asList returns value as a JSON array, or nil when it is not one.
func asList(value any) []any {
	list, isList := value.([]any)
	if !isList {
		return nil
	}
	return list
}

// stringValue returns object[key] when it is a string, or "".
func stringValue(object jsonObject, key string) string {
	value, isString := object[key].(string)
	if !isString {
		return ""
	}
	return value
}
