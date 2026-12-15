package template

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/osteele/liquid/parser"
)

// analysis is what the static pass learns about one Liquid source.
type analysis struct {
	// used are the root variables the source outputs or iterates.
	used map[string]bool
	// optional are the variables the source tests ({% if %}), defaults
	// ({{ x | default: "" }}) or otherwise tolerates missing.
	optional map[string]bool
	// locals are the names the source defines itself ({% assign %},
	// {% capture %}, loop variables).
	locals map[string]bool
}

func newAnalysis() *analysis {
	return &analysis{used: map[string]bool{}, optional: map[string]bool{}, locals: map[string]bool{}}
}

// merge adds the findings of other.
func (a *analysis) merge(other *analysis) {
	for name := range other.used {
		a.used[name] = true
	}
	for name := range other.optional {
		a.optional[name] = true
	}
	for name := range other.locals {
		a.locals[name] = true
	}
}

// required returns the variables a render must be given, sorted: used,
// neither optional nor defined by the template itself.
func (a *analysis) required() []string {
	out := []string{}
	for name := range a.used {
		if !a.optional[name] && !a.locals[name] {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

var (
	stringLiteral = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	identifier    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)
	// wholeRange matches (1..5) with literal whole-number bounds.
	wholeRange = regexp.MustCompile(`\(\s*(-?\d+)\s*\.\.\s*(-?\d+)\s*\)`)
	loopHead   = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s+in\s+(.*)$`)
	assignHead = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)$`)
)

// keywords are the words of the expression language that are not variables.
var keywords = map[string]bool{
	"true": true, "false": true, "nil": true, "null": true, "empty": true, "blank": true,
	"and": true, "or": true, "contains": true, "in": true, "forloop": true, "tablerowloop": true,
	"limit": true, "offset": true, "reversed": true, "cols": true,
}

// allowedTags are the Liquid tags of the sandbox. include and render read
// files, so they are left out; everything else the engine does not know is
// a syntax error.
var allowedTags = map[string]bool{
	"assign": true, "capture": true, "endcapture": true, "case": true, "when": true, "else": true, "endcase": true,
	"comment": true, "endcomment": true, "cycle": true, "for": true, "endfor": true, "break": true,
	"continue": true, "if": true, "elsif": true, "endif": true, "raw": true, "endraw": true,
	"tablerow": true, "endtablerow": true, "unless": true, "endunless": true,
}

// scanner walks the tokens of one source and enforces the static rules.
type scanner struct {
	limits    Limits
	result    *analysis
	skipUntil string // "endraw" or "endcomment" while inside one
	loopDepth int
}

// analyze scans source with the engine's own tokenizer, enforces the static
// rules of the sandbox and collects the variables the source uses. It does
// not parse: syntax errors come from the engine.
func analyze(source string, limits Limits) (*analysis, error) {
	if len(source) > limits.MaxSourceBytes {
		return nil, fail(ErrLimit, fmt.Sprintf("a template source may be at most %d bytes", limits.MaxSourceBytes))
	}
	walk := &scanner{limits: limits, result: newAnalysis()}
	for _, token := range parser.Scan(source, parser.SourceLoc{}, nil) {
		var err error
		switch token.Type {
		case parser.ObjTokenType:
			err = walk.object(token.Args)
		case parser.TagTokenType:
			err = walk.tag(token.Name, token.Args)
		case parser.TextTokenType, parser.TrimLeftTokenType, parser.TrimRightTokenType:
		}
		if err != nil {
			return nil, err
		}
	}
	return walk.result, nil
}

// object handles an {{ expression }}.
func (walk *scanner) object(expression string) error {
	if walk.skipUntil != "" {
		return nil
	}
	if err := checkRanges(expression, walk.limits); err != nil {
		return err
	}
	walk.result.addExpression(expression)
	return nil
}

// tag handles a {% tag %}.
func (walk *scanner) tag(name, args string) error {
	if walk.skipUntil != "" {
		if name == walk.skipUntil {
			walk.skipUntil = ""
		}
		return nil
	}
	if !allowedTags[name] {
		return fail(ErrSyntax, fmt.Sprintf("the tag %q is not available in templates", name))
	}
	switch name {
	case "raw":
		walk.skipUntil = "endraw"
		return nil
	case "comment":
		walk.skipUntil = "endcomment"
		return nil
	case "for", "tablerow":
		walk.loopDepth++
		if walk.loopDepth > walk.limits.MaxLoopNesting {
			return fail(ErrLimit, fmt.Sprintf("loops may be nested at most %d deep", walk.limits.MaxLoopNesting))
		}
	case "endfor", "endtablerow":
		walk.loopDepth = max(walk.loopDepth-1, 0)
	}
	if err := checkRanges(args, walk.limits); err != nil {
		return err
	}
	walk.result.addTag(name, args)
	return nil
}

// checkRanges allows only ranges with whole-number literal bounds and at
// most limits.MaxCollectionItems items: a range with a variable bound
// could be asked for a billion iterations.
func checkRanges(args string, limits Limits) error {
	bare := stringLiteral.ReplaceAllString(args, `""`)
	if !strings.Contains(bare, "..") {
		return nil
	}
	rest := bare
	for _, m := range wholeRange.FindAllStringSubmatch(bare, -1) {
		low, errLow := strconv.ParseInt(m[1], 10, 64)
		high, errHigh := strconv.ParseInt(m[2], 10, 64)
		if errLow != nil || errHigh != nil || high-low >= int64(limits.MaxCollectionItems) || low > high {
			return fail(ErrLimit, fmt.Sprintf("a range may have at most %d items and must count upward", limits.MaxCollectionItems))
		}
		rest = strings.Replace(rest, m[0], "", 1)
	}
	if strings.Contains(rest, "..") {
		return fail(ErrSyntax, "a range must use whole numbers, for example (1..5), not variables")
	}
	return nil
}

// addTag records the variables of one tag.
func (a *analysis) addTag(name, args string) {
	switch name {
	case "assign":
		if m := assignHead.FindStringSubmatch(args); m != nil {
			a.locals[m[1]] = true
			a.addExpression(m[2])
		}
	case "capture":
		a.locals[strings.TrimSpace(args)] = true
	case "for", "tablerow":
		if m := loopHead.FindStringSubmatch(args); m != nil {
			a.locals[m[1]] = true
			a.addExpression(m[2])
		}
	case "if", "elsif", "unless", "case", "when":
		a.markOptional(args)
	}
}

// markOptional records the variables of a condition as optional: a template
// that tests a variable does not need it.
func (a *analysis) markOptional(expression string) {
	for _, name := range rootVariables(expression) {
		a.optional[name] = true
	}
}

// addExpression records the variables of an output or an assigned value.
// A variable passed through the default filter is optional.
func (a *analysis) addExpression(expression string) {
	bare := stringLiteral.ReplaceAllString(expression, `""`)
	segments := strings.Split(bare, "|")
	defaulted := false
	for _, filter := range segments[1:] {
		if strings.TrimSpace(strings.SplitN(filter, ":", 2)[0]) == "default" {
			defaulted = true
		}
	}
	for _, name := range rootVariables(segments[0]) {
		if defaulted {
			a.optional[name] = true
		} else {
			a.used[name] = true
		}
	}
	for _, filter := range segments[1:] {
		_, arguments, found := strings.Cut(filter, ":")
		if !found {
			continue
		}
		for _, name := range rootVariables(arguments) {
			a.used[name] = true
		}
	}
}

// rootVariables returns the first segment of every variable path in an
// expression: "order.items[0].name | upcase" yields "order".
func rootVariables(expression string) []string {
	bare := stringLiteral.ReplaceAllString(expression, `""`)
	var out []string
	for _, loc := range identifier.FindAllStringIndex(bare, -1) {
		word := bare[loc[0]:loc[1]]
		if keywords[word] {
			continue
		}
		if loc[0] > 0 && bare[loc[0]-1] == '.' {
			continue // a property of an object
		}
		// A keyword argument ("limit: 2") is not a variable.
		if rest := strings.TrimLeft(bare[loc[1]:], " "); strings.HasPrefix(rest, ":") {
			continue
		}
		if !slices.Contains(out, word) {
			out = append(out, word)
		}
	}
	return out
}
