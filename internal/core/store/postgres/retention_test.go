package postgres

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestRetentionValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	stores := offlineStore(t).Stores()
	ctx := t.Context()
	org := model.NewOrgID(uuid7(t))
	msg := model.NewMessageID(uuid7(t))

	_, err := stores.Retention.ListPurgeableBodies(ctx, time.Now(), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Retention.ListPurgeableBodies(ctx, time.Time{}, 10)
	require.ErrorIs(t, err, model.ErrInvalid)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "", time.Now()), model.ErrInvalid)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Time{}), model.ErrInvalid)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, "org_bad", msg, "k", time.Now()), model.ErrInvalid)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, "msg_bad", "k", time.Now()), model.ErrNotFound)

	_, err = stores.Retention.ListPurgeableBodies(ctx, time.Now(), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Now()), model.ErrUnavailable)
}

func TestRetentionInTransactionView(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	org := model.NewOrgID(uuid7(t))
	msg := model.NewMessageID(uuid7(t))

	tx := newFakeTx()
	stores := txView(t, org, tx)
	cs, err := stores.Retention.ListPurgeableBodies(ctx, time.Now(), 10)
	require.NoError(t, err)
	assert.Empty(t, cs)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, model.NewOrgID(uuid7(t)), msg, "k", time.Now()), model.ErrNotFound,
		"another tenant inside the transaction")

	tx.rows = 1
	require.NoError(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Now()), "one row marked")

	tx.rows, tx.rowErr = 0, pgx.ErrNoRows
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Now()), model.ErrNotFound,
		"the existence check fails")

	tx = newFakeTx()
	tx.rowErr = nil // MessageExists scans nothing: false
	stores = txView(t, org, tx)
	require.ErrorIs(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Now()), model.ErrNotFound,
		"no row matched and the message does not exist")

	tx = newFakeTx()
	tx.execErr = errors.New("boom")
	stores = txView(t, org, tx)
	require.Error(t, stores.Retention.MarkBodyPurged(ctx, org, msg, "k", time.Now()))
}

// TestPurgeFunctionIsReadOnly guards the latest definition of
// concord_list_purgeable_bodies without a database: it lists candidates
// and must never lock or change a row, honors the tenant of a tenant
// transaction, and keeps the 90-day ceiling.
func TestPurgeFunctionIsReadOnly(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(Migrations(), ".")
	require.NoError(t, err)
	var def string
	for _, e := range entries {
		up := upSection(t, e.Name())
		if i := strings.Index(up, "FUNCTION concord_list_purgeable_bodies("); i >= 0 && strings.Contains(up[i:], "$fn$") {
			def = up[i:]
			def = def[:strings.LastIndex(def, "$fn$")]
		}
	}
	require.NotEmpty(t, def, "a migration defines concord_list_purgeable_bodies")
	assert.NotRegexp(t, `(?i)\b(UPDATE|DELETE|INSERT|FOR\s+(NO\s+KEY\s+)?UPDATE|FOR\s+SHARE)\b`, def)
	assert.Regexp(t, `(?i)\bSTABLE\s+SECURITY\s+DEFINER\b`, def)
	assert.Regexp(t, `(?i)current_app_org_id\(\)\s+IS\s+NULL\s+OR\s+o\.id\s*=\s*public\.current_app_org_id\(\)`, def)
	assert.Regexp(t, `(?i)hours\s*=>\s*24\s*\*\s*90\b`, def, "the 90-day ceiling")
}
