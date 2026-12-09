package deliveryresult_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/deliveryresult"
	"github.com/meghrazchi/concord/internal/core/model"
)

const msgG model.MessageID = "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2C"

// ispCounts returns concord_isp_delivery_results_total by "isp/pool/outcome".
func ispCounts(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "concord_isp_delivery_results_total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				require.Equal(t, 3, dp.Attributes.Len(), "isp, pool and outcome only")
				isp, _ := dp.Attributes.Value("isp")
				pool, _ := dp.Attributes.Value("pool")
				outcome, _ := dp.Attributes.Value("outcome")
				out[isp.AsString()+"/"+pool.AsString()+"/"+outcome.AsString()] += dp.Value
			}
		}
	}
	return out
}

func TestRecordCountsResultsByISPFamily(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	require.NoError(t, fixture.store.CreateMessage(t.Context(), orgA, model.Message{
		ID: msgG, OrgID: orgA, DomainID: domA, CredentialID: cred, Stream: model.StreamTransactional,
		Source: model.SourceREST, From: "a@x.test", CreatedAt: baseTime,
		Recipients: []model.Recipient{
			{Email: "gi@gmail.com", Type: model.RecipientTo, Status: model.RecipientSent, LastEventAt: baseTime},
			{Email: "ho@Hotmail.com", Type: model.RecipientTo, Status: model.RecipientSent, LastEventAt: baseTime},
		},
	}))
	reader := sdkmetric.NewManualReader()
	svc, err := deliveryresult.New(deliveryresult.Deps{
		Tx: fixture.store, Suppressions: fixture.store, Codec: fixture.codec, Clock: fixture.clock, Logger: slog.New(slog.DiscardHandler),
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	})
	require.NoError(t, err)
	batch := []deliveryresult.Result{
		{EventKey: "i1", Kind: deliveryresult.KindTransientFailure, ReturnPath: fixture.rp(t, orgA, msgG, 0), SMTPCode: 421},
		{EventKey: "i2", Kind: deliveryresult.KindDelivered, ReturnPath: fixture.rp(t, orgA, msgG, 0), SMTPCode: 250},
		{EventKey: "i3", Kind: deliveryresult.KindTransientFailure, ReturnPath: fixture.rp(t, orgA, msgG, 1), SMTPCode: 451},
		{EventKey: "i4", Kind: deliveryresult.KindBounce, ReturnPath: fixture.rp(t, orgA, msgA, 0), SMTPCode: 550, Enhanced: "5.1.1"},
		{EventKey: "i5", Kind: deliveryresult.KindExpiration, ReturnPath: fixture.rp(t, orgA, msgA, 1)},
		{EventKey: "i6", Kind: deliveryresult.KindFeedback, ReturnPath: fixture.rp(t, orgB, msgB, 0), FeedbackType: "abuse"},
		{EventKey: "i7", Kind: deliveryresult.KindDelivered, ReturnPath: fixture.rp(t, orgA, ghost, 0)},
	}
	_, err = svc.Record(t.Context(), batch)
	require.NoError(t, err)
	want := map[string]int64{
		"gmail/probation/deferred":     1,
		"gmail/probation/delivered":    1,
		"microsoft/probation/deferred": 1,
		"other/probation/bounced":      1,
		"other/probation/expired":      1,
	}
	assert.Equal(t, want, ispCounts(t, reader), "complaints and unattributable results are not delivery outcomes")

	_, err = svc.Record(t.Context(), batch)
	require.NoError(t, err)
	assert.Equal(t, want, ispCounts(t, reader), "a redelivered batch is not counted twice")
}

func TestISPPoolIsUnknownWithoutTheOrganization(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	reader := sdkmetric.NewManualReader()
	tx := noOrgTx{f.store}
	svc, err := deliveryresult.New(deliveryresult.Deps{
		Tx: tx, Suppressions: f.store, Codec: f.codec, Clock: f.clock, Logger: slog.New(slog.DiscardHandler),
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	})
	require.NoError(t, err)
	_, err = svc.Record(t.Context(), []deliveryresult.Result{
		{EventKey: "u1", Kind: deliveryresult.KindDelivered, ReturnPath: f.rp(t, orgB, msgB, 0), SMTPCode: 250},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"other/unknown/delivered": 1}, ispCounts(t, reader))
}
