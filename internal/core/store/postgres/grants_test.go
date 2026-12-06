package postgres

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grantRE matches one GRANT statement: its privileges, objects and
// grantees.
var grantRE = regexp.MustCompile(`(?is)\bGRANT\s+(.+?)\s+ON\s+(?:TABLE\s+)?(.+?)\s+TO\s+(.+?);`)

// upSection returns the statements of a migration's Up section without
// comments.
func upSection(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(Migrations(), name)
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	var out strings.Builder
	for line := range strings.SplitSeq(up, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

// TestMigrationGrantsKeepAppendOnlyTables guards PLAN.md §3 without a
// database: no migration may grant a runtime role a privilege that changes
// or removes audit_logs rows, and tenants may only read usage_daily (the
// metering function, owned by concord_platform, is its only writer).
func TestMigrationGrantsKeepAppendOnlyTables(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(Migrations(), ".")
	require.NoError(t, err)
	mutating := regexp.MustCompile(`(?i)\b(UPDATE|DELETE|TRUNCATE|ALL)\b`)
	table := func(objects, name string) bool {
		return regexp.MustCompile(`(?i)(^|[\s,.])` + name + `($|[\s,])`).MatchString(objects)
	}
	seenAuditGrant := false
	for _, e := range entries {
		for _, m := range grantRE.FindAllStringSubmatch(upSection(t, e.Name()), -1) {
			privileges, objects, grantees := m[1], m[2], m[3]
			if strings.Contains(strings.ToUpper(objects), "FUNCTION") || strings.Contains(strings.ToUpper(objects), "SCHEMA") {
				continue
			}
			if table(objects, "audit_logs") {
				seenAuditGrant = true
				assert.False(t, mutating.MatchString(privileges),
					"%s: audit_logs is append-only, but %q is granted to %s", e.Name(), privileges, grantees)
			}
			if table(objects, "usage_daily") && strings.Contains(grantees, "concord_app") {
				assert.Equal(t, "SELECT", strings.ToUpper(strings.TrimSpace(privileges)),
					"%s: concord_app may only read usage_daily", e.Name())
			}
		}
	}
	assert.True(t, seenAuditGrant, "the grant parser found the audit_logs grant of 00001")
}
