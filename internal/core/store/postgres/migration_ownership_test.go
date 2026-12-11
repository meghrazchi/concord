package postgres

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	// ownedFunctionRE matches ALTER FUNCTION name(args) OWNER TO role.
	ownedFunctionRE = regexp.MustCompile(`(?is)\bALTER\s+FUNCTION\s+([a-z0-9_.]+)\s*\([^)]*\)\s+OWNER\s+TO\s+([a-z0-9_]+)`)
	// replacedFunctionRE matches CREATE OR REPLACE FUNCTION name(.
	replacedFunctionRE = regexp.MustCompile(`(?is)\bCREATE\s+OR\s+REPLACE\s+FUNCTION\s+([a-z0-9_.]+)\s*\(`)
)

// replacedOwnedFunctions returns the functions that up replaces although a
// migration before it (owned) gave them to a role. The migrator is not a
// superuser and only has SET on the roles it creates, so replacing a
// function such a role owns fails with "must be owner of function"; a
// change adds a new function (created by the migrator, then ALTER FUNCTION
// ... OWNER TO) and a later migration drops the old one.
func replacedOwnedFunctions(up string, owned map[string]string) []string {
	var violations []string
	for _, m := range replacedFunctionRE.FindAllStringSubmatch(up, -1) {
		if role, ok := owned[m[1]]; ok {
			violations = append(violations, m[1]+" (owned by "+role+")")
		}
	}
	return violations
}

// TestMigrationsNeverReplaceARoleOwnedFunction guards the class "a migration
// replaces a SECURITY DEFINER function an earlier one handed to a role" (00028
// failed every migrate run in CI that way) without a database.
func TestMigrationsNeverReplaceARoleOwnedFunction(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(Migrations(), ".")
	require.NoError(t, err)
	owned := map[string]string{}
	for _, e := range entries {
		up := upSection(t, e.Name())
		for _, v := range replacedOwnedFunctions(up, owned) {
			t.Errorf("%s replaces %s: add a new function and drop the old one in a later migration", e.Name(), v)
		}
		for _, m := range ownedFunctionRE.FindAllStringSubmatch(up, -1) {
			owned[strings.ToLower(m[1])] = m[2]
		}
	}
	assert.Contains(t, owned, "concord_purge_organization", "the parser found the ownership change of 00027")
}

func TestReplacedOwnedFunctionsDetector(t *testing.T) {
	t.Parallel()
	owned := map[string]string{"concord_x": "concord_role"}
	assert.Equal(t, []string{"concord_x (owned by concord_role)"},
		replacedOwnedFunctions("CREATE OR REPLACE FUNCTION concord_x(p uuid) RETURNS int AS $$ $$;", owned))
	assert.Empty(t, replacedOwnedFunctions("CREATE OR REPLACE FUNCTION concord_y(p uuid) RETURNS int AS $$ $$;", owned), "a function nobody gave away")
	assert.Empty(t, replacedOwnedFunctions("DROP FUNCTION concord_x(uuid);", owned))
}
