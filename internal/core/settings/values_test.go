package settings_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/settings"
)

func TestEffectiveIntegerAccessors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		value    any
		min, max int
		want     int
		wantErr  error
	}{
		{name: "inside the bounds", value: int64(42), min: 0, max: 100, want: 42},
		{name: "at the lower bound", value: int64(0), min: 0, max: 100, want: 0},
		{name: "at the upper bound", value: int64(100), min: 0, max: 100, want: 100},
		{name: "below the lower bound", value: int64(-1), min: 0, max: 100, wantErr: settings.ErrOutsideBounds},
		{name: "above the upper bound", value: int64(101), min: 0, max: 100, wantErr: settings.ErrOutsideBounds},
		{name: "above 32 bits whatever the bounds", value: int64(math.MaxInt32) + 1, min: 0, max: math.MaxInt, wantErr: settings.ErrOutsideBounds},
		{name: "below 32 bits whatever the bounds", value: int64(math.MinInt32) - 1, min: math.MinInt, max: 0, wantErr: settings.ErrOutsideBounds},
		{name: "not an integer", value: "ten", min: 0, max: 100, wantErr: settings.ErrType},
		{name: "no value", value: nil, min: 0, max: 100, wantErr: settings.ErrType},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := settings.Effective{Value: test.value}.Int(test.min, test.max)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}

	wide, err := settings.Effective{Value: int64(1) << 40}.Int64()
	require.NoError(t, err)
	assert.Equal(t, int64(1)<<40, wide, "Int64 returns values beyond 32 bits unchanged")
	_, err = settings.Effective{Value: true}.Int64()
	require.ErrorIs(t, err, settings.ErrType)
}

const settingsImport = "github.com/meghrazchi/concord/internal/core/settings"

// TestCatalogValuesAreReadThroughAccessors keeps every reader of the
// catalog on Effective.Int and Effective.Int64: code outside this package
// that asserts on an Effective's raw Value converts it itself, and an
// unchecked 64-bit conversion truncates or wraps a limit (CodeQL
// go/incorrect-integer-conversion, which golangci-lint cannot see on 64-bit
// builds). A file that imports this package and asserts on a field named
// Value fails here.
func TestCatalogValuesAreReadThroughAccessors(t *testing.T) {
	t.Parallel()
	var offenders []string
	for _, root := range []string{"../..", "../../../cmd"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if path != root && (entry.Name() == "settings" && filepath.Base(filepath.Dir(path)) == "core" || entry.Name() == "testdata") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			if !importsSettings(parsed) {
				return nil
			}
			ast.Inspect(parsed, func(node ast.Node) bool {
				assertion, ok := node.(*ast.TypeAssertExpr)
				if !ok || assertion.Type == nil {
					return true
				}
				if selector, ok := assertion.X.(*ast.SelectorExpr); ok && selector.Sel.Name == "Value" {
					offenders = append(offenders, path)
				}
				return true
			})
			return nil
		})
		require.NoError(t, err)
	}
	assert.Empty(t, offenders, "read catalog values with Effective.Int or Effective.Int64, not by asserting on Value")
}

func importsSettings(file *ast.File) bool {
	for _, spec := range file.Imports {
		if path, err := strconv.Unquote(spec.Path.Value); err == nil && path == settingsImport {
			return true
		}
	}
	return false
}
