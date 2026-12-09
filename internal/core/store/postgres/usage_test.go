package postgres

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func TestUsageValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	stores := offlineStore(t).Stores()
	ctx := t.Context()
	org := model.NewOrgID(uuid7(t))
	day := model.UTCDay(time.Now())
	ok := model.UsageFilter{From: day, To: day}

	_, err := stores.Usage.MeterUsage(ctx, time.Now(), 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Usage.MeterUsage(ctx, time.Time{}, 10)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Usage.ListUsage(ctx, org, model.UsageFilter{From: day, To: day.Add(-24 * time.Hour)})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = stores.Usage.ListUsage(ctx, "org_bad", ok)
	require.ErrorIs(t, err, model.ErrInvalid)

	_, err = stores.Usage.MeterUsage(ctx, time.Now(), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = stores.Usage.ListUsage(ctx, org, ok)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestUsageInTransactionView(t *testing.T) {
	t.Parallel()
	org := model.NewOrgID(uuid7(t))
	tx := newFakeTx()
	tx.rowErr = nil
	st := txView(t, org, tx)
	_, err := st.Usage.MeterUsage(t.Context(), time.Now(), 10)
	require.Error(t, err, "a result that is not two counts")
	day := model.UTCDay(time.Now())
	rows, err := st.Usage.ListUsage(t.Context(), org, model.UsageFilter{From: day, To: day})
	require.NoError(t, err)
	assert.Empty(t, rows)
	_, err = st.Usage.ListUsage(t.Context(), model.NewOrgID(uuid7(t)), model.UsageFilter{From: day, To: day})
	require.ErrorIs(t, err, model.ErrNotFound, "another tenant inside the transaction")
}

func TestUsageConversions(t *testing.T) {
	t.Parallel()
	r, err := meterResult([]int64{3, 7})
	require.NoError(t, err)
	assert.Equal(t, model.MeterResult{Messages: 3, Events: 7}, r)
	_, err = meterResult(nil)
	require.Error(t, err)

	org := uuid.New()
	local := time.Date(2026, 3, 4, 0, 0, 0, 0, time.FixedZone("x", 3600))
	day := toUsageDay(&storedb.ListUsageRow{
		OrgID: org, Day: pgtype.Date{Time: local, Valid: true}, Stream: "marketing",
		Messages: 1, Accepted: 2, Rejected: 3, Suppressed: 4, SizeBytes: 5, Sent: 6, Delivered: 7, Deferred: 8,
		Bounced: 9, Complained: 10,
	})
	assert.Equal(t, model.UsageDay{
		OrgID: toOrgID(org), Day: time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC), Stream: model.StreamMarketing,
		Counters: model.UsageCounters{
			Messages: 1, Accepted: 2, Rejected: 3, Suppressed: 4, SizeBytes: 5, Sent: 6, Delivered: 7, Deferred: 8,
			Bounced: 9, Complained: 10,
		},
	}, day)
}

// TestMeterUsageLocksUsageRowsInKeyOrder guards against deadlocks between
// concurrent metering passes without a database: the latest definition of
// concord_meter_usage must feed its usage_daily upsert in key order, so
// every pass locks overlapping rows in the same order.
func TestMeterUsageLocksUsageRowsInKeyOrder(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(Migrations(), ".")
	require.NoError(t, err)
	var def string
	for _, e := range entries {
		up := upSection(t, e.Name())
		if i := strings.Index(up, "FUNCTION concord_meter_usage("); i >= 0 && strings.Contains(up[i:], "$fn$") {
			def = up[i:]
		}
	}
	require.NotEmpty(t, def, "a migration defines concord_meter_usage")
	ordered := regexp.MustCompile(`(?is)INSERT\s+INTO\s+public\.usage_daily\b[^;]*?\bFROM\s+totals\s+ORDER\s+BY\s+org_id\s*,\s*day\s*,\s*stream\s+ON\s+CONFLICT`)
	assert.Regexp(t, ordered, def, "the usage_daily upsert must lock rows in (org_id, day, stream) order")
}
