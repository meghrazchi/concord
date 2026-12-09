package ratelimit_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ratelimit"
	"github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

type failing struct{}

func (failing) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, model.ErrUnavailable
}

func counts(t *testing.T, reader *sdkmetric.ManualReader) (map[string]int64, uint64) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]int64{}
	var observations uint64
	for _, sm := range rm.ScopeMetrics {
		for _, metric := range sm.Metrics {
			switch metric.Name {
			case "concord_ratelimit_decisions_total":
				for _, dp := range metric.Data.(metricdata.Sum[int64]).DataPoints {
					assert.Equal(t, 2, dp.Attributes.Len(), "only driver and decision: never a key or tenant")
					driver, _ := dp.Attributes.Value(attribute.Key("driver"))
					assert.Equal(t, "memory", driver.AsString())
					decision, _ := dp.Attributes.Value(attribute.Key("decision"))
					got[decision.AsString()] += dp.Value
				}
			case "concord_ratelimit_check_duration_seconds":
				for _, dp := range metric.Data.(metricdata.Histogram[float64]).DataPoints {
					observations += dp.Count
				}
			}
		}
	}
	return got, observations
}

func TestInstrumentRecordsDecisions(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	l, err := ratelimit.Instrument(memory.New(clock.NewManual(time.Unix(0, 0))), "memory", meter)
	require.NoError(t, err)
	limit := ports.RateLimit{Limit: 1, Window: time.Minute}

	d, err := l.Allow(t.Context(), "org:a", limit, 1)
	require.NoError(t, err)
	assert.True(t, d.Allowed)
	d, err = l.Allow(t.Context(), "org:a", limit, 1)
	require.NoError(t, err)
	assert.False(t, d.Allowed)
	_, err = l.Allow(t.Context(), "", limit, 1)
	require.ErrorIs(t, err, model.ErrInvalid)

	f, err := ratelimit.Instrument(failing{}, "memory", meter)
	require.NoError(t, err)
	_, err = f.Allow(t.Context(), "org:a", limit, 1)
	require.ErrorIs(t, err, model.ErrUnavailable, "errors pass through unchanged")

	got, observations := counts(t, reader)
	assert.Equal(t, map[string]int64{"allowed": 1, "denied": 1, "invalid": 1, "error": 1}, got)
	assert.Equal(t, uint64(4), observations)
}

func TestInstrumentDefaults(t *testing.T) {
	t.Parallel()
	_, err := ratelimit.Instrument(nil, "memory", nil)
	require.Error(t, err)
	l, err := ratelimit.Instrument(failing{}, "memory", nil)
	require.NoError(t, err)
	_, err = l.Allow(t.Context(), "k", ports.RateLimit{Limit: 1, Window: time.Second}, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
}
