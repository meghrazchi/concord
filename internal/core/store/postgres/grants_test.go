package postgres

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grantRE matches one GRANT statement, also the one inside ALTER DEFAULT
// PRIVILEGES: its privileges, objects and grantees. It never spans a
// statement boundary, so a role grant (GRANT role TO role) cannot swallow
// the next statement.
var grantRE = regexp.MustCompile(`(?is)\bGRANT\s+([^;]+?)\s+ON\s+([^;]+?)\s+TO\s+([^;]+?);`)

var (
	mutatingRE = regexp.MustCompile(`(?i)\b(UPDATE|DELETE|TRUNCATE|ALL)\b`)
	// allTablesRE matches objects that cover every table: ON ALL TABLES IN
	// SCHEMA, and ON TABLES of ALTER DEFAULT PRIVILEGES.
	allTablesRE = regexp.MustCompile(`(?i)^\s*(ALL\s+TABLES\s+IN\s+SCHEMA\b|TABLES\s*$)`)
	// tenantRE matches the grantees a tenant's session acts as.
	tenantRE = regexp.MustCompile(`(?i)\b(concord_app|PUBLIC)\b`)
	// otherObjectRE matches objects that are not tables.
	otherObjectRE = regexp.MustCompile(`(?i)^\s*(SCHEMA|FUNCTION|FUNCTIONS|ALL\s+FUNCTIONS|ROUTINE|ROUTINES|ALL\s+ROUTINES|PROCEDURE|PROCEDURES|ALL\s+PROCEDURES|SEQUENCE|SEQUENCES|ALL\s+SEQUENCES|TYPE|TYPES|DOMAIN|LANGUAGE|DATABASE|TABLESPACE|FOREIGN|LARGE\s+OBJECT|PARAMETER)\b`)
)

// appendOnlyTables are the tables no role may be granted a privilege that
// changes or removes rows of: the audit log (PLAN.md §3) and the credit
// ledger (ADR-027 addendum, credits and gift credits).
var appendOnlyTables = []string{"audit_logs", "credit_ledger"}

// grantViolations returns the grants in sql that break PLAN.md §3:
// audit_logs and credit_ledger are append-only for every role, and concord_app may only read
// usage_daily. A grant on every table of a schema (or a default privilege
// on future tables) counts as a grant on both.
func grantViolations(sql string) []string {
	var out []string
	hasTable := func(objects, name string) bool {
		return regexp.MustCompile(`(?i)(^|[\s,.])` + name + `($|[\s,])`).MatchString(objects)
	}
	for _, m := range grantRE.FindAllStringSubmatch(sql, -1) {
		privileges, objects, grantees := strings.TrimSpace(m[1]), strings.TrimSpace(m[2]), strings.TrimSpace(m[3])
		all := allTablesRE.MatchString(objects)
		if !all && otherObjectRE.MatchString(objects) {
			continue
		}
		for _, table := range appendOnlyTables {
			if (all || hasTable(objects, table)) && mutatingRE.MatchString(privileges) {
				out = append(out, fmt.Sprintf("%s is append-only, but %q on %q is granted to %s", table, privileges, objects, grantees))
			}
		}
		if (all || hasTable(objects, "usage_daily")) && tenantRE.MatchString(grantees) &&
			!strings.EqualFold(privileges, "SELECT") {
			out = append(out, fmt.Sprintf("concord_app may only read usage_daily, but %q on %q is granted to %s", privileges, objects, grantees))
		}
	}
	return out
}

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
	seenAuditGrant := false
	for _, e := range entries {
		up := upSection(t, e.Name())
		for _, v := range grantViolations(up) {
			t.Errorf("%s: %s", e.Name(), v)
		}
		for _, m := range grantRE.FindAllStringSubmatch(up, -1) {
			if regexp.MustCompile(`(?i)\baudit_logs\b`).MatchString(m[2]) {
				seenAuditGrant = true
			}
		}
	}
	assert.True(t, seenAuditGrant, "the grant parser found the audit_logs grant of 00001")
}

func TestGrantViolations(t *testing.T) {
	t.Parallel()
	bad := map[string]string{
		"update audit_logs":        "GRANT SELECT, UPDATE ON audit_logs TO concord_app;",
		"update credit_ledger":     "GRANT SELECT, INSERT, UPDATE ON credit_ledger TO concord_app;",
		"delete credit_ledger":     "GRANT DELETE ON TABLE public.credit_ledger TO concord_platform;",
		"truncate credit_ledger":   "GRANT TRUNCATE ON credit_ledger TO concord_migrator;",
		"table keyword":            "GRANT DELETE ON TABLE public.audit_logs TO concord_platform;",
		"in a list":                "GRANT SELECT, INSERT, UPDATE, DELETE ON\n  messages, audit_logs\n  TO concord_app;",
		"all privileges":           "GRANT ALL PRIVILEGES ON audit_logs TO concord_app;",
		"write usage_daily":        "GRANT SELECT, INSERT ON usage_daily TO concord_app;",
		"usage_daily to public":    "GRANT UPDATE ON usage_daily TO PUBLIC;",
		"all tables in schema":     "GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO concord_app;",
		"all tables read+insert":   "GRANT SELECT, INSERT ON ALL TABLES IN SCHEMA public TO concord_app;",
		"default privileges":       "ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT UPDATE ON TABLES TO concord_app;",
		"after a role grant":       "GRANT concord_platform TO concord_migrator;\nGRANT UPDATE ON audit_logs TO concord_app;",
		"column grant on audit":    "GRANT UPDATE (actor_id) ON audit_logs TO concord_platform;",
		"all tables to platform":   "GRANT TRUNCATE ON ALL TABLES IN SCHEMA public TO concord_platform;",
		"default privileges (all)": "ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO concord_app;",
	}
	for name, sql := range bad {
		assert.NotEmpty(t, grantViolations(sql), name)
	}
	good := map[string]string{
		"append":                "GRANT SELECT, INSERT ON audit_logs TO concord_app;",
		"append the ledger":     "GRANT SELECT, INSERT ON credit_ledger TO concord_app;",
		"read usage":            "GRANT SELECT ON usage_daily TO concord_app;",
		"platform writes usage": "GRANT SELECT, INSERT, UPDATE ON usage_daily TO concord_platform;",
		"schema":                "GRANT USAGE, CREATE ON SCHEMA public TO concord_platform;",
		"function":              "GRANT EXECUTE ON FUNCTION concord_meter_usage(timestamptz, bigint) TO concord_app;",
		"all tables read only":  "GRANT SELECT ON ALL TABLES IN SCHEMA public TO concord_app;",
		"sequences":             "GRANT USAGE, UPDATE ON ALL SEQUENCES IN SCHEMA public TO concord_app;",
		"default read":          "ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO concord_app;",
		"other tables":          "GRANT SELECT, INSERT, UPDATE, DELETE ON messages, audit_logs_archive TO concord_app;",
		"role grant":            "GRANT concord_platform TO concord_migrator;",
	}
	for name, sql := range good {
		assert.Empty(t, grantViolations(sql), name)
	}
}
