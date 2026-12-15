package docsite

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/meghrazchi/concord/internal/tools"
)

const toolsDir = "tools/"

// toolArea is the part of a tool name before the dot ("send.transactional"
// belongs to "send").
func toolArea(name string) string {
	area, _, _ := strings.Cut(name, ".")
	return area
}

func toolAnchor(name string) string { return "tool-" + name }

func areaPagePath(area string) string { return toolsDir + area + ".html" }

func buildTools(src Source) ([]page, error) {
	if len(src.Tools) == 0 {
		return nil, nil
	}
	catalog := append([]tools.Tool(nil), src.Tools...)
	sort.Slice(catalog, func(a, b int) bool { return catalog[a].Name < catalog[b].Name })
	byArea := map[string][]tools.Tool{}
	var areas []string
	for index := range catalog {
		tool := catalog[index]
		area := toolArea(tool.Name)
		if _, seen := byArea[area]; !seen {
			areas = append(areas, area)
		}
		byArea[area] = append(byArea[area], tool)
	}

	pages := []page{toolsIndexPage(catalog)}
	for _, area := range areas {
		areaPage, err := toolsAreaPage(area, byArea[area])
		if err != nil {
			return nil, err
		}
		pages = append(pages, areaPage)
	}
	return pages, nil
}

func toolsIndexPage(catalog []tools.Tool) page {
	pagePath := toolsDir + "index.html"
	rows := make([][]markup, 0, len(catalog))
	scopeUse := map[string]int{}
	for index := range catalog {
		tool := catalog[index]
		rows = append(rows, []markup{
			anchorLink(relativeLink(pagePath, areaPagePath(toolArea(tool.Name))+"#"+toolAnchor(tool.Name)), code(tool.Name)),
			code(tool.Scope),
			text(string(tool.Risk)),
			text(firstSentence(tool.Description)),
		})
		scopeUse[tool.Scope]++
	}
	scopes := make([]string, 0, len(scopeUse))
	for scope := range scopeUse {
		scopes = append(scopes, scope)
	}
	sort.Strings(scopes)
	scopeRows := make([][]markup, 0, len(scopes))
	for _, scope := range scopes {
		scopeRows = append(scopeRows, []markup{code(scope), text(strconv.Itoa(scopeUse[scope]))})
	}
	body := concat(
		simple("h1", "Agent tools"),
		paragraphs("The tool registry is the single list of what an AI agent can do through Concord. The same tools are served over MCP (Streamable HTTP and stdio) and as REST tool-calling definitions in Anthropic and OpenAI formats. A tool is visible only to a key that holds its scope."),
		simple("h2", "Risk classes"),
		table("Risk classes", []string{"Risk", "Meaning"}, [][]markup{
			{code(string(tools.RiskRead)), text("Only reads state; runs freely within its scope.")},
			{code(string(tools.RiskWrite)), text("Changes state but never sends mail; idempotent.")},
			{code(string(tools.RiskSend)), text("Sends mail. Budgeted per token, confirmation needed above the recipient threshold, refused when the audit record cannot be written.")},
		}),
		simple("h2", "Tools"),
		table("All tools", []string{"Tool", "Scope", "Risk", "Summary"}, rows),
		simple("h2", "Scopes"),
		table("Scopes the tools require", []string{"Scope", "Tools"}, scopeRows),
	)
	return page{path: pagePath, title: "Agent tools", section: sectionTools, body: body}
}

func toolsAreaPage(area string, areaTools []tools.Tool) (page, error) {
	pagePath := areaPagePath(area)
	parts := make([]markup, 1, 1+len(areaTools))
	parts[0] = simple("h1", "Tools: "+area)
	for index := range areaTools {
		section, err := toolSection(areaTools[index])
		if err != nil {
			return page{}, err
		}
		parts = append(parts, section)
	}
	return page{path: pagePath, title: "Tools: " + area, section: sectionTools, body: concat(parts...)}, nil
}

func toolSection(tool tools.Tool) (markup, error) {
	input, err := decodeToolSchema(tool.Name, "input", tool.InputSchema)
	if err != nil {
		return "", err
	}
	output, err := decodeToolSchema(tool.Name, "output", tool.OutputSchema)
	if err != nil {
		return "", err
	}
	confirmation := "never"
	if tool.Confirmation != nil {
		confirmation = "when the call is large (see the description)"
	}
	facts := table("Facts about "+tool.Name, []string{"Property", "Value"}, [][]markup{
		{text("Scope"), code(tool.Scope)},
		{text("Risk class"), text(string(tool.Risk))},
		{text("Name in Anthropic and OpenAI formats"), code(tool.APIName())},
		{text("Human confirmation"), text(confirmation)},
	})
	return withClass("section", "tool",
		element("h2", []attr{{"id", toolAnchor(tool.Name)}}, code(tool.Name)),
		element("p", nil, strongText(tool.Title)),
		paragraphs(tool.Description),
		facts,
		simple("h3", "Input"),
		toolSchemaRenderer(input).propertyTable("Input of "+tool.Name, input),
		rawJSON("Input JSON Schema", input),
		simple("h3", "Output"),
		toolSchemaRenderer(output).propertyTable("Output of "+tool.Name, output),
		rawJSON("Output JSON Schema", output),
	), nil
}

func decodeToolSchema(name, kind string, raw json.RawMessage) (jsonObject, error) {
	var schema jsonObject
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("docsite: %s schema of tool %s: %w", kind, name, err)
	}
	return schema, nil
}

// toolSchemaRenderer resolves "#/$defs/<name>" references inside one tool
// schema; the raw schema, shown beside the table, holds the definitions.
func toolSchemaRenderer(root jsonObject) schemaRenderer {
	const definitionsPrefix = "#/$defs/"
	return schemaRenderer{
		resolve: func(ref string) jsonObject {
			name, found := strings.CutPrefix(ref, definitionsPrefix)
			if !found {
				return nil
			}
			return asObject(asObject(root["$defs"])[name])
		},
		target: func(ref string) refTarget {
			return refTarget{label: ref[strings.LastIndex(ref, "/")+1:]}
		},
	}
}
