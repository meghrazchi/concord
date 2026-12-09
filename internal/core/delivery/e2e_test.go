package delivery_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/delivery"
	"github.com/meghrazchi/concord/internal/core/model"
)

// e2e returns the data point of concord_tx_e2e_duration_seconds, if any.
func e2e(t *testing.T, reader *sdkmetric.ManualReader) (metricdata.HistogramDataPoint[float64], bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "concord_tx_e2e_duration_seconds" {
				continue
			}
			assert.Equal(t, "s", m.Unit)
			h, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok)
			require.Len(t, h.DataPoints, 1)
			assert.Zero(t, h.DataPoints[0].Attributes.Len(), "no labels: no tenant, no recipient")
			return h.DataPoints[0], true
		}
	}
	return metricdata.HistogramDataPoint[float64]{}, false
}

func meteredFixture(t *testing.T) (*fixture, *sdkmetric.ManualReader) {
	t.Helper()
	f := newFixture(t, true)
	reader := sdkmetric.NewManualReader()
	f.deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	return f, reader
}

func TestTransactionalEndToEndIsMeasuredOnFirstHandoff(t *testing.T) {
	t.Parallel()
	fixture, reader := meteredFixture(t)
	fixture.message(t, liveCred, "ana@example.org", "later@example.org")
	dispatcher := fixture.dispatcher(t)

	fixture.clock.Advance(300 * time.Millisecond)
	require.ErrorIs(t, dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	dp, ok := e2e(t, reader)
	require.True(t, ok, "ana was handed over on the first attempt")
	assert.Equal(t, uint64(1), dp.Count)
	assert.InDelta(t, 0.3, dp.Sum, 1e-9, "intake to handoff")

	// The retry of the remotely deferred recipient is the receiver's
	// schedule, not Concord's: not measured.
	fixture.clock.Advance(time.Hour)
	require.ErrorIs(t, dispatcher.Dispatch(t.Context(), orgID, msgID, model.StreamTransactional), delivery.ErrDeferred)
	dp, _ = e2e(t, reader)
	assert.Equal(t, uint64(1), dp.Count)
}

func TestEndToEndIsNotMeasuredForSandboxOrMarketing(t *testing.T) {
	t.Parallel()
	t.Run("sandbox", func(t *testing.T) {
		t.Parallel()
		f, reader := meteredFixture(t)
		f.message(t, testCred, "ana@example.org")
		require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
		_, ok := e2e(t, reader)
		assert.False(t, ok)
	})
	t.Run("marketing", func(t *testing.T) {
		t.Parallel()
		f, reader := meteredFixture(t)
		f.marketing(t, "From: billing@acme.com\r\nList-Unsubscribe: <https://acme.com/u/1>\r\n"+
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nSubject: hi\r\n\r\nbody\r\n", "ana@example.org")
		require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamMarketing))
		require.Len(t, f.transport.msgs, 1, "handed over")
		_, ok := e2e(t, reader)
		assert.False(t, ok, "only the transactional stream has the end-to-end SLO")
	})
	t.Run("all bounced", func(t *testing.T) {
		t.Parallel()
		f, reader := meteredFixture(t)
		f.message(t, liveCred, "bounce@example.org")
		require.NoError(t, f.dispatcher(t).Dispatch(t.Context(), orgID, msgID, model.StreamTransactional))
		_, ok := e2e(t, reader)
		assert.False(t, ok, "nothing was handed over")
	})
}
