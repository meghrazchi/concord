package telemetry

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The metric rules (observability skill §3) checked on every non-test Go
// file of the repository:
//
//   - a histogram's name is a literal; a duration histogram (name ending in
//     _seconds, or unit "s") declares unit "s" (and a size histogram, name
//     ending in _bytes, unit "By"), so WithCentralBuckets gives it
//     second-scale (or byte-scale) buckets unless it passes its own;
//   - a histogram of any other unit passes its own
//     metric.WithExplicitBucketBoundaries: the SDK defaults (0, 5, 10, …)
//     fit almost nothing;
//   - every attribute key recorded on a metric (metric.WithAttributes,
//     attribute.NewSet) can be read from the code and is not refused by
//     DeniedAttribute (personal data, secrets, tenant identifiers, raw
//     paths, addresses), unless allowedAttributes names it.

// violation is one broken rule.
type violation struct {
	pos  string
	rule string
}

func (v violation) String() string { return v.pos + ": " + v.rule }

var histogramConstructors = map[string]bool{"Float64Histogram": true, "Int64Histogram": true}

// attributeConstructors are the attribute package's KeyValue constructors.
var attributeConstructors = map[string]bool{
	"String": true, "StringSlice": true, "Int": true, "IntSlice": true, "Int64": true, "Int64Slice": true,
	"Float64": true, "Float64Slice": true, "Bool": true, "BoolSlice": true, "Stringer": true,
}

// checkPackage checks the files of one package (they share the index used
// to resolve attribute variables and fields).
func checkPackage(fset *token.FileSet, files []*ast.File) []violation {
	index := indexAttributeValues(files)
	var out []violation
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pos := fset.Position(call.Pos()).String()
			switch {
			case histogramConstructors[sel.Sel.Name] && len(call.Args) > 0 && !forwards(call):
				out = append(out, checkHistogram(pos, call)...)
			case isPkgCall(sel, "metric", "WithAttributes") || isPkgCall(sel, "attribute", "NewSet"):
				for _, arg := range call.Args {
					out = append(out, checkAttributeArg(pos, arg, index)...)
				}
			}
			return true
		})
	}
	return out
}

// forwards reports a wrapper passing its caller's name and options on
// (WithCentralBuckets): the caller's own call is the one checked.
func forwards(call *ast.CallExpr) bool {
	_, lit := stringLit(call.Args[0])
	return call.Ellipsis.IsValid() && !lit
}

func isPkgCall(sel *ast.SelectorExpr, pkg, name string) bool {
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == pkg && sel.Sel.Name == name
}

func checkHistogram(pos string, call *ast.CallExpr) []violation {
	name, ok := stringLit(call.Args[0])
	if !ok {
		return []violation{{pos, "histogram name must be a string literal (the rule checker reads it)"}}
	}
	var unit string
	var hasBuckets bool
	for _, opt := range call.Args[1:] {
		optionCall, ok := opt.(*ast.CallExpr)
		if !ok {
			continue
		}
		optSel, ok := optionCall.Fun.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		switch optSel.Sel.Name {
		case "WithUnit":
			if len(optionCall.Args) == 1 {
				unit, _ = stringLit(optionCall.Args[0])
			}
		case "WithExplicitBucketBoundaries":
			hasBuckets = true
		}
	}
	var out []violation
	switch {
	case strings.HasSuffix(name, "_seconds") && unit != "s":
		out = append(out, violation{pos, fmt.Sprintf(`%s: a duration histogram declares metric.WithUnit("s") (got %q)`, name, unit)})
	case strings.HasSuffix(name, "_bytes") && unit != "By":
		out = append(out, violation{pos, fmt.Sprintf(`%s: a size histogram declares metric.WithUnit("By") (got %q)`, name, unit)})
	}
	if _, central := BucketsForUnit(unit); !central && !hasBuckets {
		out = append(out, violation{pos, fmt.Sprintf("%s: histogram on the SDK default buckets (0, 5, 10, …): "+
			"declare a unit with central buckets (s, ms, By) or pass metric.WithExplicitBucketBoundaries", name)})
	}
	return out
}

// checkAttributeArg checks the keys of one argument of WithAttributes or
// NewSet.
func checkAttributeArg(pos string, arg ast.Expr, index map[string][]string) []violation {
	keys, ok := attributeKeys(arg, index)
	if !ok {
		return []violation{{pos, fmt.Sprintf("metric attribute %s: cannot read its key; build it with "+
			`attribute.String("key", …) where it is recorded, or in a variable or field of this package`, exprString(arg))}}
	}
	var out []violation
	for _, k := range keys {
		if reason, denied := DeniedAttribute("", k); denied && !allowedForSome(k) {
			out = append(out, violation{pos, fmt.Sprintf("metric attribute %q is not allowed: %s", k, reason)})
		}
	}
	return out
}

func allowedForSome(key string) bool {
	_, ok := allowedAttributes[key]
	return ok
}

// attributeKeys returns the keys of a KeyValue expression: a constructor
// call with a literal key, attribute.Key("k").String(…), or a variable or
// field assigned one of those in the package.
func attributeKeys(e ast.Expr, index map[string][]string) ([]string, bool) {
	switch typedExpr := e.(type) {
	case *ast.CallExpr:
		sel, ok := typedExpr.Fun.(*ast.SelectorExpr)
		if !ok {
			return nil, false
		}
		if isAttributeConstructor(sel) && len(typedExpr.Args) > 0 {
			k, ok := stringLit(typedExpr.Args[0])
			return []string{k}, ok
		}
		if inner, ok := sel.X.(*ast.CallExpr); ok {
			if is, ok := inner.Fun.(*ast.SelectorExpr); ok && isPkgCall(is, "attribute", "Key") && len(inner.Args) == 1 {
				k, ok := stringLit(inner.Args[0])
				return []string{k}, ok
			}
		}
	case *ast.Ident:
		keys, ok := index[typedExpr.Name]
		return keys, ok
	case *ast.SelectorExpr:
		keys, ok := index[typedExpr.Sel.Name]
		return keys, ok
	}
	return nil, false
}

func isAttributeConstructor(sel *ast.SelectorExpr) bool {
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "attribute" && attributeConstructors[sel.Sel.Name]
}

// indexAttributeValues maps the names of variables and struct fields that
// the package assigns a KeyValue with a readable key to those keys.
func indexAttributeValues(files []*ast.File) map[string][]string {
	index := map[string][]string{}
	add := func(name string, value ast.Expr) {
		if keys, ok := attributeKeys(value, nil); ok {
			index[name] = append(index[name], keys...)
		}
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch typedNode := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range typedNode.Lhs {
					if i < len(typedNode.Rhs) {
						add(lastName(lhs), typedNode.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				for i, name := range typedNode.Names {
					if i < len(typedNode.Values) {
						add(name.Name, typedNode.Values[i])
					}
				}
			case *ast.KeyValueExpr:
				if id, ok := typedNode.Key.(*ast.Ident); ok {
					add(id.Name, typedNode.Value)
				}
			}
			return true
		})
	}
	return index
}

func lastName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func stringLit(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func exprString(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return exprString(x.X) + "." + x.Sel.Name
	case *ast.CallExpr:
		return exprString(x.Fun) + "(…)"
	}
	return fmt.Sprintf("%T", e)
}

// repoRoot is the directory holding go.mod above the working directory.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "go.mod not found")
		dir = parent
	}
}

// checkTree parses every non-test Go file below dirs, package by package.
func checkTree(dirs ...string) ([]violation, int, error) {
	fset := token.NewFileSet()
	byDir := map[string][]*ast.File{}
	for _, root := range dirs {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			byDir[filepath.Dir(path)] = append(byDir[filepath.Dir(path)], f)
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, 0, err
		}
	}
	var out []violation
	for _, files := range byDir {
		out = append(out, checkPackage(fset, files)...)
	}
	slices.SortFunc(out, func(a, b violation) int { return strings.Compare(a.pos, b.pos) })
	return out, len(byDir), nil
}

// TestInstrumentsFollowTheMetricRules is the guard of the whole class
// "metric that cannot be measured or leaks": it fails for any histogram on
// default buckets and any denied attribute key anywhere in the code.
func TestInstrumentsFollowTheMetricRules(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	got, packages, err := checkTree(filepath.Join(root, "internal"), filepath.Join(root, "cmd"), filepath.Join(root, "pkg"))
	require.NoError(t, err)
	require.Greater(t, packages, 20, "the scan must reach the repository's packages")
	for _, v := range got {
		t.Error(v.String())
	}
}

func TestMetricRulesCatchViolations(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		src  string
		want []string // substrings, one per expected violation
	}{
		"seconds histogram without unit": {
			src:  `m.Float64Histogram("concord_x_duration_seconds")`,
			want: []string{`declares metric.WithUnit("s")`, "SDK default buckets"},
		},
		"bytes histogram in seconds": {
			src:  `m.Int64Histogram("concord_x_size_bytes", metric.WithUnit("s"))`,
			want: []string{`declares metric.WithUnit("By")`},
		},
		"ratio histogram on defaults": {
			src:  `m.Float64Histogram("concord_x_ratio")`,
			want: []string{"SDK default buckets"},
		},
		"computed name": {
			src:  `m.Float64Histogram(name, metric.WithUnit("s"))`,
			want: []string{"string literal"},
		},
		"email attribute": {
			src:  `c.Add(ctx, 1, metric.WithAttributes(attribute.String("recipient_email", e)))`,
			want: []string{`"recipient_email"`},
		},
		"org id through attribute.Key": {
			src:  `c.Add(ctx, 1, metric.WithAttributes(attribute.Key("concord.org_id").String(o)))`,
			want: []string{`"concord.org_id"`},
		},
		"raw path in a variable": {
			src:  "p := attribute.String(\"url.path\", r.URL.Path)\n\tc.Add(ctx, 1, metric.WithAttributes(p))",
			want: []string{`"url.path"`},
		},
		"token in a set": {
			src:  `_ = attribute.NewSet(attribute.String("token", tok))`,
			want: []string{`"token"`},
		},
		"unreadable key": {
			src:  `c.Add(ctx, 1, metric.WithAttributes(attrsFor(r)...))`,
			want: []string{"cannot read its key"},
		},
		"compliant code": {
			src: "class := attribute.String(\"code_class\", c)\n\t" +
				`m.Float64Histogram("concord_x_duration_seconds", metric.WithUnit("s"))` + "\n\t" +
				`m.Int64Histogram("concord_x_size_bytes", metric.WithUnit("By"))` + "\n\t" +
				`m.Float64Histogram("concord_x_ratio", metric.WithExplicitBucketBoundaries(0.1, 0.5))` + "\n\t" +
				`m.Float64Histogram("concord_x_check_seconds", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.0001))` + "\n\t" +
				`m.Float64Histogram(name, opts...)` + "\n\t" +
				`m.Float64Histogram("concord_x_check_seconds", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.0001))` + "\n\t" +
				`c.Add(ctx, 1, metric.WithAttributes(class, attribute.String("outcome", o), s.driver))` + "\n\t" +
				`g.Record(ctx, 1, metric.WithAttributes(attribute.String("ip", ip)))` + "\n\t" +
				`_ = holder{driver: attribute.String("driver", d)}`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := "package p\n\nfunc f() {\n\t" + tc.src + "\n}\n"
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "p.go", src, parser.SkipObjectResolution)
			require.NoError(t, err)
			got := checkPackage(fset, []*ast.File{f})
			require.Len(t, got, len(tc.want), "violations: %v", got)
			for i, w := range tc.want {
				assert.Contains(t, got[i].rule, w)
			}
		})
	}
}

func TestCheckTreeReportsUnparsableFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.go"), []byte("package"), 0o600))
	_, _, err := checkTree(dir)
	require.Error(t, err)
	_, n, err := checkTree(filepath.Join(dir, "missing"))
	require.NoError(t, err, "an absent directory (no pkg/) is not an error")
	assert.Zero(t, n)
}
