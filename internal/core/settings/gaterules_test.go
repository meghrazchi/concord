package settings_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/settings"
)

// policyGateNames reads the names of the policy gates from the source of
// internal/core/policy: every `func (X) Name() string { return "..." }`.
func policyGateNames(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../policy/*.go")
	require.NoError(t, err)
	var names []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err, file)
		for _, declaration := range parsed.Decls {
			fn, ok := declaration.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Name" || fn.Body == nil || len(fn.Body.List) != 1 {
				continue
			}
			ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
			if !ok || len(ret.Results) != 1 {
				continue
			}
			if lit, ok := ret.Results[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				name, err := strconv.Unquote(lit.Value)
				require.NoError(t, err)
				names = append(names, name)
			}
		}
	}
	return names
}

// switchWords are the parts of a key that name a hard rule of ADR-032
// point 3, which no setting may switch.
var switchWords = []string{
	"unsubscribe", "suppression", "suppress", "complaint", "hard_bounce", "tenant_isolation", "rls", "policy", "compliance", "scan",
}

// namesWord reports whether key contains word as whole parts: bounded by
// the start or end of the key, a dot or an underscore. The category
// "domains" does not name the gate "domain".
func namesWord(key, word string) bool {
	for start := 0; ; {
		index := strings.Index(key[start:], word)
		if index < 0 {
			return false
		}
		index += start
		end := index + len(word)
		boundedBefore := index == 0 || key[index-1] == '.' || key[index-1] == '_'
		boundedAfter := end == len(key) || key[end] == '.' || key[end] == '_'
		if boundedBefore && boundedAfter {
			return true
		}
		start = index + 1
	}
}

// gateViolations returns what makes a setting able to disable a gate: a
// setting whose key names a gate or a hard rule must be a numeric threshold
// with a floor above zero and a finite ceiling, never a bool, an enum or text.
func gateViolations(registry *settings.Registry, gates []string) []string {
	var violations []string
	for _, setting := range registry.All() {
		named := slices.ContainsFunc(append(slices.Clone(gates), switchWords...), func(word string) bool {
			return namesWord(setting.Key, word)
		})
		if !named {
			continue
		}
		low, high := ordinalOf(setting.Min), ordinalOf(setting.Max)
		if (setting.Type != settings.TypeInt && setting.Type != settings.TypeDuration) || low < 1 || high <= low {
			violations = append(violations, setting.Key)
		}
	}
	return violations
}

func ordinalOf(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case interface{ Nanoseconds() int64 }:
		return n.Nanoseconds()
	}
	return 0
}

func TestNoSettingCanDisableAPolicyGate(t *testing.T) {
	t.Parallel()
	gates := policyGateNames(t)
	require.Contains(t, gates, "suppression", "the test reads the gates of the policy package")
	require.Contains(t, gates, "daily_quota")
	require.Contains(t, gates, "scan")

	registry, err := settings.Default()
	require.NoError(t, err)
	assert.Empty(t, gateViolations(registry, gates), "a setting that names a gate is a numeric threshold, never a switch")
	for _, setting := range registry.All() {
		if setting.Type == settings.TypeBool {
			for _, word := range append(slices.Clone(gates), switchWords...) {
				assert.False(t, namesWord(setting.Key, word), "a bool setting must not name a policy gate or a hard rule: %s", setting.Key)
			}
		}
	}
}

// The detector itself: it flags the shapes it must refuse.
func TestGateViolationDetector(t *testing.T) {
	t.Parallel()
	staff := []settings.StaffRole{settings.StaffAdmin}
	build := func(setting settings.Setting) *settings.Registry {
		setting.Category, setting.Description, setting.Scope, setting.StaffRoles = strings.Split(setting.Key, ".")[0], "x", settings.ScopePlatform, staff
		registry, err := settings.NewRegistry(setting)
		require.NoError(t, err)
		return registry
	}
	gates := []string{"suppression", "daily_quota"}
	tests := map[string]struct {
		setting settings.Setting
		flagged bool
	}{
		"bool that switches a gate":   {settings.Setting{Key: "mail.suppression_enabled", Type: settings.TypeBool, Default: true}, true},
		"enum that names a rule":      {settings.Setting{Key: "mail.unsubscribe_mode", Type: settings.TypeEnum, Default: "on", Allowed: []string{"on", "off"}}, true},
		"threshold that can be zero":  {settings.Setting{Key: "sending.daily_quota", Type: settings.TypeInt, Default: int64(5), Min: int64(0), Max: int64(10)}, true},
		"threshold with a real floor": {settings.Setting{Key: "sending.daily_quota", Type: settings.TypeInt, Default: int64(5), Min: int64(1), Max: int64(10)}, false},
		"unrelated bool":              {settings.Setting{Key: "mail.dark_mode", Type: settings.TypeBool, Default: false}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			violations := gateViolations(build(tc.setting), gates)
			assert.Equal(t, tc.flagged, len(violations) > 0)
		})
	}
}

// Every limit a gate reads is an int with a floor of at least one, so a
// staff value can lower or raise a threshold but never make it unlimited.
func TestGateLimitsAreBoundedThresholds(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	for _, key := range []string{settings.KeyDailyQuota, settings.KeyMCPHourlyBudget} {
		setting, ok := registry.Lookup(key)
		require.True(t, ok, key)
		assert.Equal(t, settings.TypeInt, setting.Type, key)
		assert.GreaterOrEqual(t, ordinalOf(setting.Min), int64(1), key)
		assert.NotNil(t, setting.PlanLimit, "%s follows the plan", key)
		assert.Equal(t, settings.ScopeOrganization, setting.Scope, key)
		assert.True(t, setting.Sensitive, "%s loosens a limit, so changing it needs confirmation", key)
	}
}
