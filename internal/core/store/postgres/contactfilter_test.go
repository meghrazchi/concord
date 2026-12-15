package postgres

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

// qualifiedColumn matches alias.column in a statement text.
var qualifiedColumn = regexp.MustCompile(`\b([a-z_]+)\.[a-z_]+\b`)

// TestContactFilterSQLUsesOnlyTheStatementAliases guards the whole class of
// "relation alias does not exist" failures (SQLSTATE 42P01) without a
// database: ListContacts selects FROM contacts c and the audience check
// aliases audience_members m, so a filter fragment may qualify columns with
// c or m only. The integration suite proves the results; this test keeps a
// misnamed alias from reaching it.
func TestContactFilterSQLUsesOnlyTheStatementAliases(t *testing.T) {
	t.Parallel()
	fields := map[string]any{
		"email": "ana@example.org", "status": "pending", "timezone": "UTC", "consent_source": "import",
		"consent_at": "2026-01-01T00:00:00Z", "created_at": "2026-01-01T00:00:00Z", "attributes.plan": "pro",
	}
	operators := []string{"eq", "neq", "contains", "starts_with", "gt", "gte", "lt", "lte"}
	for field, operand := range fields {
		for _, op := range operators {
			for _, shape := range []string{`%s`, `{"not":%s}`, `{"and":[%s]}`, `{"or":[%s,%s]}`} {
				leaf := fmt.Sprintf(`{"field":%q,"op":%q,"value":%q}`, field, op, operand)
				filter, err := model.ParseSegmentFilter([]byte(fmt.Sprintf(shape, leaf, leaf)))
				if err != nil {
					continue // an operator the field does not support
				}
				var b sqlBuilder
				require.NoError(t, b.contactWhere(1, model.ContactFilter{Segment: filter}), "%s %s", field, op)
				for _, match := range qualifiedColumn.FindAllStringSubmatch(b.text.String(), -1) {
					assert.Contains(t, []string{"c", "m"}, match[1], "%s %s: %s", field, op, b.text.String())
				}
			}
		}
	}
	var in sqlBuilder
	filter, err := model.ParseSegmentFilter([]byte(`{"field":"status","op":"in","value":["pending","subscribed"]}`))
	require.NoError(t, err)
	require.NoError(t, in.contactWhere(1, model.ContactFilter{Segment: filter}))
	assert.NotRegexp(t, `\bcondition\.`, in.text.String())
}
