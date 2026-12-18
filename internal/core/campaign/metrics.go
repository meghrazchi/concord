package campaign

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
)

// metrics records the progress and the lag of fan-outs. Labels are fixed
// enumerations: never an organization, campaign, contact or address.
type metrics struct {
	recipients metric.Int64Counter
	runs       metric.Int64Counter
	startLag   metric.Float64Histogram
	batchTime  metric.Float64Histogram
}

func newMetrics(meter metric.Meter) (metrics, error) {
	recipients, err := meter.Int64Counter("concord_core_campaign_recipients_total",
		metric.WithDescription("Contacts of campaigns by outcome (sent, suppressed, skipped): the fan-out progress."))
	if err != nil {
		return metrics{}, fmt.Errorf("campaign: metrics: %w", err)
	}
	runs, err := meter.Int64Counter("concord_core_campaign_runs_total",
		metric.WithDescription("Fan-out runs of campaigns by how they ended (completed, paused, failed, stopped)."))
	if err != nil {
		return metrics{}, fmt.Errorf("campaign: metrics: %w", err)
	}
	startLag, err := meter.Float64Histogram("concord_core_campaign_start_lag_seconds",
		metric.WithDescription("Seconds between a campaign's send time and the start of its fan-out."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(1, 5, 15, 30, 60, 120, 300, 900, 3600))
	if err != nil {
		return metrics{}, fmt.Errorf("campaign: metrics: %w", err)
	}
	batchTime, err := meter.Float64Histogram("concord_core_campaign_batch_seconds",
		metric.WithDescription("Seconds one fan-out batch took, from reading the contacts to recording the outcomes."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.1, 0.5, 1, 2, 5, 10, 30, 60))
	if err != nil {
		return metrics{}, fmt.Errorf("campaign: metrics: %w", err)
	}
	return metrics{recipients: recipients, runs: runs, startLag: startLag, batchTime: batchTime}, nil
}

func (m metrics) counted(ctx context.Context, counts model.CampaignCounts) {
	for outcome, count := range map[model.CampaignOutcome]int64{
		model.OutcomeSent: counts.Sent, model.OutcomeSuppressed: counts.Suppressed, model.OutcomeSkipped: counts.Skipped,
	} {
		if count > 0 {
			m.recipients.Add(ctx, count, metric.WithAttributes(attribute.String("outcome", string(outcome))))
		}
	}
}

func (m metrics) ended(ctx context.Context, how string) {
	m.runs.Add(ctx, 1, metric.WithAttributes(attribute.String("result", how)))
}

func (m metrics) started(ctx context.Context, lag time.Duration) {
	m.startLag.Record(ctx, max(lag, 0).Seconds())
}

func (m metrics) batch(ctx context.Context, took time.Duration) {
	m.batchTime.Record(ctx, took.Seconds())
}
