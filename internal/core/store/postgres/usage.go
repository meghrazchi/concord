//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// usageStreams is the number of streams a usage_daily day can hold
// (transactional, marketing, inbound); it bounds ListUsage.
const usageStreams = 3

// MeterUsage implements ports.UsageStore through the SECURITY DEFINER
// concord_meter_usage: one statement claims unmetered rows (FOR NO KEY
// UPDATE SKIP LOCKED: concurrent passes never meter the same row), marks
// them and adds them to usage_daily, so a row is counted exactly once.
func (v *view) MeterUsage(ctx context.Context, now time.Time, limit int) (model.MeterResult, error) {
	if limit <= 0 {
		return model.MeterResult{}, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return model.MeterResult{}, err
	}
	var metered []int64
	err := v.platformCall(ctx, "meter usage", true, func(q *storedb.Queries) error {
		var err error
		metered, err = q.MeterUsage(ctx, storedb.MeterUsageParams{
			MeteredAt: now, RowLimit: int64(min(limit, ports.MaxMeterBatch)),
		})
		return err
	})
	if err != nil {
		return model.MeterResult{}, err
	}
	return meterResult(metered)
}

// meterResult converts the function's [messages, events] array.
func meterResult(metered []int64) (model.MeterResult, error) {
	if len(metered) != 2 {
		return model.MeterResult{}, fmt.Errorf("postgres: meter usage: unexpected result of %d values", len(metered))
	}
	return model.MeterResult{Messages: int(metered[0]), Events: int(metered[1])}, nil
}

// ListUsage implements ports.UsageStore.
func (v *view) ListUsage(ctx context.Context, orgID model.OrgID, filter model.UsageFilter) ([]model.UsageDay, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return nil, err
	}
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	var rows []storedb.ListUsageRow
	err = v.tenantCall(ctx, "list usage", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListUsage(ctx, storedb.ListUsageParams{
			OrgID: org, FromDay: pgtype.Date{Time: filter.From, Valid: true}, ToDay: pgtype.Date{Time: filter.To, Valid: true},
			Stream:   string(filter.Stream),
			RowLimit: int64(model.UsageDaysBetween(filter.From, filter.To) * usageStreams),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.UsageDay, len(rows))
	for i := range rows {
		out[i] = toUsageDay(&rows[i])
	}
	return out, nil
}

func toUsageDay(r *storedb.ListUsageRow) model.UsageDay {
	return model.UsageDay{
		OrgID: toOrgID(r.OrgID), Day: model.UTCDay(r.Day.Time), Stream: model.Stream(r.Stream),
		Counters: model.UsageCounters{
			Messages: r.Messages, Accepted: r.Accepted, Rejected: r.Rejected, Suppressed: r.Suppressed,
			SizeBytes: r.SizeBytes, Sent: r.Sent, Delivered: r.Delivered, Deferred: r.Deferred,
			Bounced: r.Bounced, Complained: r.Complained,
		},
	}
}
