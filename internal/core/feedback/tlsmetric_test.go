package feedback_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
)

// tlsFailures returns concord_tls_rpt_failure_total by "policy/result".
func tlsFailures(t *testing.T, reader *sdkmetric.ManualReader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "concord_tls_rpt_failure_total" {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				require.Equal(t, 2, dp.Attributes.Len(), "no domain or organization label")
				p, _ := dp.Attributes.Value("policy_type")
				r, _ := dp.Attributes.Value("result_type")
				out[p.AsString()+"/"+r.AsString()] += dp.Value
			}
		}
	}
	return out
}

func TestStoredTLSReportsCountFailedSessions(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	reader := sdkmetric.NewManualReader()
	var err error
	env.svc, err = feedback.New(feedback.Deps{
		Tx: env.store, Domains: env.store, Tokens: env.tokens, IDs: idgen.New(env.clk), Clock: env.clk, Signals: env.warn,
		PlatformIPs: func() []netip.Addr { return []netip.Addr{platform} },
		Meter:       sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	}, feedback.Config{})
	require.NoError(t, err)
	d := env.domain(t, "acme.example")
	rcpt := "tlsrpt+" + env.tokens.Token(d.ID) + "@concord.example"

	res, err := env.svc.Ingest(t.Context(), rcpt, gz(t, tlsJSON("acme.example", "t1")))
	require.NoError(t, err)
	require.Equal(t, model.IngestStored, res.Outcome)
	want := map[string]int64{"sts/certificate-expired": 2, "sts/other": 1}
	assert.Equal(t, want, tlsFailures(t, reader), "3 failed sessions, 2 explained; successes are not failures")

	res, err = env.svc.Ingest(t.Context(), rcpt, gz(t, tlsJSON("acme.example", "t1")))
	require.NoError(t, err)
	require.Equal(t, model.IngestDuplicate, res.Outcome)
	assert.Equal(t, want, tlsFailures(t, reader), "a duplicate report is not counted again")
}
