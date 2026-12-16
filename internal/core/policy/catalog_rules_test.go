package policy_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// catalogUses are the only identifiers of the settings package the policy
// package may use: the two limits its quota gates enforce, and the types
// that carry their value and source. The catalog holds thresholds, never
// switches: no setting can turn a gate off (ADR-032 point 3), and the
// policy engine reads no other key from it. Adding to this list is a
// decision to review, not a drive-by edit.
var catalogUses = []string{"Effective", "Source", "SourceOverride", "KeyDailyQuota", "KeyMCPHourlyBudget"}

func TestPolicyReadsOnlyLimitsFromTheCatalog(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	used := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err, file)
		ast.Inspect(parsed, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := selector.X.(*ast.Ident); ok && pkg.Name == "settings" {
				used[selector.Sel.Name] = true
				assert.Contains(t, catalogUses, selector.Sel.Name, "%s reads settings.%s: only limits may come from the catalog", file, selector.Sel.Name)
			}
			return true
		})
	}
	assert.True(t, used["KeyDailyQuota"] && used["KeyMCPHourlyBudget"], "the quota and MCP budget gates read their limits through the catalog")
}
