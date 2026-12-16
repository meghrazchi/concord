package docsite

import (
	"regexp"
	"strconv"
	"strings"
)

// renderedMarkdown is a rendered document and its title (the first H1).
type renderedMarkdown struct {
	title string
	body  markup
}

// The renderer covers the Markdown the repository's guides use: headings,
// paragraphs, lists (nested), fenced code, tables, block quotes, rules and
// inline code, emphasis and links. Everything else, raw HTML included, is
// shown as escaped text, so a guide can never inject markup.
var (
	headingPattern  = regexp.MustCompile(`^(#{1,6})\s+(.*?)\s*#*\s*$`)
	listItemPattern = regexp.MustCompile(`^(\s*)([-*+]|\d+[.)])\s+(.*)$`)
	tableSeparator  = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$`)
	horizontalRule  = regexp.MustCompile(`^\s*(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	fencePattern    = regexp.MustCompile("^\\s*(```+|~~~+)\\s*(\\S*)")
	autolinkPattern = regexp.MustCompile(`^<((?:https?://|mailto:)[^\s<>]+)>`)
)

func renderMarkdown(source string, links markdownLinks) renderedMarkdown {
	state := &markdownState{links: links, usedIDs: map[string]int{}}
	body := state.blocks(strings.Split(strings.ReplaceAll(source, "\r\n", "\n"), "\n"))
	return renderedMarkdown{title: state.title, body: body}
}

type markdownState struct {
	links   markdownLinks
	usedIDs map[string]int
	title   string
}

// blocks renders a run of lines as block elements.
func (s *markdownState) blocks(lines []string) markup {
	var out []markup
	for index := 0; index < len(lines); {
		block, consumed := s.block(lines[index:])
		out = append(out, block)
		index += consumed
	}
	return concat(out...)
}

// block renders the block at the start of lines and returns how many lines
// it used (always at least one).
func (s *markdownState) block(lines []string) (markup, int) {
	line := lines[0]
	switch {
	case strings.TrimSpace(line) == "":
		return "", 1
	case fencePattern.MatchString(line):
		return s.fencedCode(lines)
	case headingPattern.MatchString(line):
		return s.heading(line), 1
	case horizontalRule.MatchString(line):
		return markup("<hr>"), 1
	case strings.HasPrefix(strings.TrimSpace(line), ">"):
		return s.blockQuote(lines)
	case len(lines) > 1 && strings.Contains(line, "|") && isTableSeparator(lines[1]):
		return s.table(lines)
	case listItemPattern.MatchString(line):
		return s.list(lines)
	}
	return s.paragraph(lines)
}

func (s *markdownState) heading(line string) markup {
	match := headingPattern.FindStringSubmatch(line)
	level := len(match[1])
	if level == 1 && s.title == "" {
		s.title = plainText(match[2])
	}
	identifier := s.uniqueID(slugify(plainText(match[2])))
	return element("h"+strconv.Itoa(level), []attr{{"id", identifier}}, s.inline(match[2]))
}

// uniqueID suffixes repeated heading ids the way GitHub does (-1, -2).
func (s *markdownState) uniqueID(base string) string {
	count := s.usedIDs[base]
	s.usedIDs[base] = count + 1
	if count == 0 {
		return base
	}
	return base + "-" + strconv.Itoa(count)
}

func (s *markdownState) fencedCode(lines []string) (markup, int) {
	opening := fencePattern.FindStringSubmatch(lines[0])
	fence := opening[1]
	var content []string
	consumed := 1
	for ; consumed < len(lines); consumed++ {
		if strings.HasPrefix(strings.TrimSpace(lines[consumed]), fence) {
			consumed++
			break
		}
		content = append(content, lines[consumed])
	}
	var attrs []attr
	if opening[2] != "" {
		attrs = []attr{{"class", "language-" + slugify(opening[2])}}
	}
	return element("pre", nil, element("code", attrs, text(strings.Join(content, "\n")))), consumed
}

func (s *markdownState) blockQuote(lines []string) (markup, int) {
	var inner []string
	consumed := 0
	for ; consumed < len(lines); consumed++ {
		trimmed := strings.TrimSpace(lines[consumed])
		if !strings.HasPrefix(trimmed, ">") {
			break
		}
		inner = append(inner, strings.TrimPrefix(strings.TrimPrefix(trimmed, ">"), " "))
	}
	return element("blockquote", nil, s.blocks(inner)), consumed
}

func (s *markdownState) table(lines []string) (markup, int) {
	header := splitTableRow(lines[0])
	headerCells := make([]markup, len(header))
	for index, cell := range header {
		headerCells[index] = element("th", []attr{{"scope", "col"}}, s.inline(cell))
	}
	consumed := 2
	var rows []markup
	for ; consumed < len(lines) && strings.Contains(lines[consumed], "|") && strings.TrimSpace(lines[consumed]) != ""; consumed++ {
		cells := splitTableRow(lines[consumed])
		rendered := make([]markup, len(cells))
		for index, cell := range cells {
			rendered[index] = element("td", nil, s.inline(cell))
		}
		rows = append(rows, element("tr", nil, rendered...))
	}
	return withClass("div", "table-scroll", element("table", nil,
		element("thead", nil, element("tr", nil, headerCells...)),
		element("tbody", nil, rows...))), consumed
}

// splitTableRow splits a table row at pipes that are not escaped or inside
// code spans, and drops the empty cells the outer pipes leave.
func splitTableRow(row string) []string {
	row = strings.TrimSpace(row)
	var cells []string
	var current strings.Builder
	inCode := false
	for index := 0; index < len(row); index++ {
		char := row[index]
		switch {
		case char == '\\' && index+1 < len(row) && row[index+1] == '|':
			current.WriteByte('|')
			index++
		case char == '`':
			inCode = !inCode
			current.WriteByte(char)
		case char == '|' && !inCode:
			cells = append(cells, strings.TrimSpace(current.String()))
			current.Reset()
		default:
			current.WriteByte(char)
		}
	}
	cells = append(cells, strings.TrimSpace(current.String()))
	if strings.HasPrefix(row, "|") {
		cells = cells[1:]
	}
	if strings.HasSuffix(row, "|") && !strings.HasSuffix(row, `\|`) && len(cells) > 0 {
		cells = cells[:len(cells)-1]
	}
	return cells
}

// list renders consecutive items at the indent of the first one. Lines
// indented deeper belong to the current item: list items among them become a
// nested list, the rest continue its text.
func (s *markdownState) list(lines []string) (markup, int) {
	first := listItemPattern.FindStringSubmatch(lines[0])
	baseIndent := len(first[1])
	tag := "ul"
	if first[2][0] >= '0' && first[2][0] <= '9' {
		tag = "ol"
	}
	var items []markup
	consumed := 0
	for consumed < len(lines) {
		match := listItemPattern.FindStringSubmatch(lines[consumed])
		if len(match) == 0 || len(match[1]) != baseIndent {
			break
		}
		textLines := []string{match[3]}
		var nested []string
		consumed++
		for consumed < len(lines) && continuesItem(lines[consumed], baseIndent) {
			if listItemPattern.MatchString(lines[consumed]) || len(nested) > 0 {
				nested = append(nested, lines[consumed])
			} else {
				textLines = append(textLines, strings.TrimSpace(lines[consumed]))
			}
			consumed++
		}
		item := []markup{s.inline(strings.Join(textLines, " "))}
		if len(nested) > 0 {
			item = append(item, s.blocks(nested))
		}
		items = append(items, element("li", nil, item...))
	}
	return element(tag, nil, items...), consumed
}

// continuesItem reports whether a line belongs to the list item whose
// marker has baseIndent spaces before it.
func continuesItem(line string, baseIndent int) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	return len(line)-len(strings.TrimLeft(line, " ")) > baseIndent
}

func (s *markdownState) paragraph(lines []string) (markup, int) {
	var content []string
	consumed := 0
	for ; consumed < len(lines); consumed++ {
		line := lines[consumed]
		if strings.TrimSpace(line) == "" || (consumed > 0 && startsBlock(lines[consumed:])) {
			break
		}
		content = append(content, strings.TrimSpace(line))
	}
	return element("p", nil, s.inline(strings.Join(content, " "))), consumed
}

func startsBlock(lines []string) bool {
	line := lines[0]
	return fencePattern.MatchString(line) || headingPattern.MatchString(line) ||
		listItemPattern.MatchString(line) || strings.HasPrefix(strings.TrimSpace(line), ">") ||
		(len(lines) > 1 && strings.Contains(line, "|") && isTableSeparator(lines[1]))
}

// inline renders code spans, emphasis, links and escapes. Unmatched markers
// are plain text.
func (s *markdownState) inline(source string) markup {
	var out []markup
	var plain strings.Builder
	for index := 0; index < len(source); {
		rendered, used := s.inlineToken(source[index:])
		if used == 0 {
			plain.WriteByte(source[index])
			index++
			continue
		}
		if plain.Len() > 0 {
			out = append(out, text(plain.String()))
			plain.Reset()
		}
		out = append(out, rendered)
		index += used
	}
	if plain.Len() > 0 {
		out = append(out, text(plain.String()))
	}
	return concat(out...)
}

// inlineToken renders the inline construct at the start of rest and returns
// the bytes it used, or 0 when rest starts with plain text.
func (s *markdownState) inlineToken(rest string) (markup, int) {
	switch {
	case isEscape(rest):
		return text(rest[1:2]), 2
	case rest[0] == '`':
		return codeSpan(rest)
	case strings.HasPrefix(rest, "**"):
		return s.delimited(rest, "**", "strong")
	case rest[0] == '*' && len(rest) > 1 && rest[1] != ' ':
		return s.delimited(rest, "*", "em")
	case rest[0] == '[' || strings.HasPrefix(rest, "!["):
		return s.link(rest)
	case rest[0] == '<':
		return autolink(rest)
	}
	return "", 0
}

// isEscape reports whether rest starts with a backslash escape.
func isEscape(rest string) bool {
	return rest[0] == '\\' && len(rest) > 1 && strings.ContainsRune("\\`*_{}[]()#+-.!|<>~", rune(rest[1]))
}

// codeSpan renders "`code`"; the content is never interpreted.
func codeSpan(rest string) (markup, int) {
	end := strings.IndexByte(rest[1:], '`')
	if end < 0 {
		return "", 0
	}
	return code(rest[1 : 1+end]), end + 2
}

// delimited renders text between two marks (for example "**") as tag.
func (s *markdownState) delimited(rest, mark, tag string) (markup, int) {
	end := strings.Index(rest[len(mark):], mark)
	if end <= 0 {
		return "", 0
	}
	return element(tag, nil, s.inline(rest[len(mark):len(mark)+end])), end + 2*len(mark)
}

// autolink renders "<https://example.com>"; other angle brackets are text.
func autolink(rest string) (markup, int) {
	match := autolinkPattern.FindStringSubmatch(rest)
	if match == nil {
		return "", 0
	}
	return anchorLink(match[1], text(match[1])), len(match[0])
}

// link renders "[label](target)" (an image becomes its alt text) and
// returns how many bytes it used, or 0 when rest does not start a link.
func (s *markdownState) link(rest string) (markup, int) {
	isImage := strings.HasPrefix(rest, "!")
	start := 0
	if isImage {
		start = 1
	}
	closing := matchingBracket(rest, start)
	if closing < 0 {
		return "", 0
	}
	target, targetLength := parseLinkTarget(rest[closing+1:])
	if targetLength == 0 {
		return "", 0
	}
	used := closing + 1 + targetLength
	label := rest[start+1 : closing]
	if isImage {
		return text(label), used
	}
	href, ok := s.links.destination(target)
	if !ok {
		return s.inline(label), used
	}
	return anchorLink(href, s.inline(label)), used
}

// matchingBracket returns the index of the ']' that closes the '[' at start.
func matchingBracket(source string, start int) int {
	depth := 0
	for index := start; index < len(source); index++ {
		switch source[index] {
		case '\\':
			index++
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				return index
			}
		}
	}
	return -1
}

var linkInHeading = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)

// plainText strips the inline markers of a heading, for titles and ids.
var inlineMarkers = strings.NewReplacer("`", "", "**", "", "*", "")

func plainText(source string) string {
	stripped := linkInHeading.ReplaceAllString(source, "$1")
	return strings.TrimSpace(inlineMarkers.Replace(stripped))
}

// isTableSeparator reports whether line is a table's header separator, such
// as "| --- | :-: |". It must hold a pipe, so a lone "---" stays a rule.
func isTableSeparator(line string) bool {
	return strings.Contains(line, "|") && tableSeparator.MatchString(line)
}

// parseLinkTarget reads "(target)" or "(target "title")" at the start of
// rest. Parentheses inside the target must balance. It returns the target
// and the bytes used, or 0 when rest does not start a target.
func parseLinkTarget(rest string) (string, int) {
	if !strings.HasPrefix(rest, "(") {
		return "", 0
	}
	depth := 0
	for index := range len(rest) {
		switch rest[index] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				target, _, _ := strings.Cut(strings.TrimSpace(rest[1:index]), " ")
				return target, index + 1
			}
		}
	}
	return "", 0
}
