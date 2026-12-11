package orgcleanup_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/orgcleanup"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	firstOrg  = "org_01HZZZZZZZZZZZZZZZZZZZZZZA"
	secondOrg = "org_01HZZZZZZZZZZZZZZZZZZZZZZB"
)

var errDown = errors.New("down")

// fakeCore lists purged organizations until they are reported completed.
type fakeCore struct {
	pending     []string
	completed   []string
	listErr     error
	completeErr error
}

func (f *fakeCore) ListPurgedOrganizations(context.Context, *connect.Request[corev1.ListPurgedOrganizationsRequest]) (*connect.Response[corev1.ListPurgedOrganizationsResponse], error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return connect.NewResponse(&corev1.ListPurgedOrganizationsResponse{OrgIds: append([]string(nil), f.pending...)}), nil
}

func (f *fakeCore) CompleteOrganizationCleanup(_ context.Context, request *connect.Request[corev1.CompleteOrganizationCleanupRequest]) (*connect.Response[corev1.CompleteOrganizationCleanupResponse], error) {
	if f.completeErr != nil {
		return nil, f.completeErr
	}
	orgID := request.Msg.GetOrgId()
	f.completed = append(f.completed, orgID)
	for i, id := range f.pending {
		if id == orgID {
			f.pending = append(f.pending[:i], f.pending[i+1:]...)
			break
		}
	}
	return connect.NewResponse(&corev1.CompleteOrganizationCleanupResponse{Applied: true}), nil
}

// recorder is a SearchEraser and an ObjectEraser that records the
// organizations it was asked to erase and fails the ones in failFor.
type recorder struct {
	erased  []string
	failFor map[string]error
}

func (r *recorder) record(orgID string) error {
	r.erased = append(r.erased, orgID)
	return r.failFor[orgID]
}

func (r *recorder) EraseOrg(_ context.Context, orgID string) error { return r.record(orgID) }

func (r *recorder) DeleteOrganization(_ context.Context, orgID string) error { return r.record(orgID) }

type fixture struct {
	core        *fakeCore
	search      *recorder
	attachments *recorder
	exports     *recorder
	clock       *clock.Manual
	reader      *sdkmetric.ManualReader
	worker      *orgcleanup.Worker
}

func newFixture(t *testing.T, pending ...string) *fixture {
	t.Helper()
	f := &fixture{
		core: &fakeCore{pending: pending}, search: &recorder{}, attachments: &recorder{}, exports: &recorder{},
		clock: clock.NewManual(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)), reader: sdkmetric.NewManualReader(),
	}
	worker, err := orgcleanup.New(orgcleanup.Options{
		Sync: f.core, Search: f.search, Attachments: f.attachments, Exports: f.exports, Clock: f.clock,
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(f.reader)).Meter("test"),
	})
	require.NoError(t, err)
	f.worker = worker
	return f
}

// counts sums a counter's points by the value of one attribute.
func (f *fixture) counts(t *testing.T, name, attributeKey string) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(t.Context(), &collected))
	out := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != name {
				continue
			}
			for _, point := range m.Data.(metricdata.Sum[int64]).DataPoints {
				value, _ := point.Attributes.Value(attribute.Key(attributeKey))
				out[value.AsString()] += point.Value
			}
		}
	}
	return out
}

func TestNewRequiresSync(t *testing.T) {
	t.Parallel()
	_, err := orgcleanup.New(orgcleanup.Options{})
	require.Error(t, err)
}

func TestPassRemovesEveryStoreThenReports(t *testing.T) {
	t.Parallel()
	env := newFixture(t, firstOrg, secondOrg)

	require.NoError(t, env.worker.Pass(t.Context()))
	for name, store := range map[string]*recorder{"search": env.search, "attachments": env.attachments, "exports": env.exports} {
		assert.Equal(t, []string{firstOrg, secondOrg}, store.erased, name)
	}
	assert.Equal(t, []string{firstOrg, secondOrg}, env.core.completed)
	assert.Equal(t, map[string]int64{"completed": 2}, env.counts(t, "concord_inbox_org_cleanups_total", "outcome"))
	assert.Equal(t, env.clock.Now(), env.worker.LastSuccess())

	require.NoError(t, env.worker.Pass(t.Context()), "nothing is pending any more")
	assert.Len(t, env.search.erased, 2, "a finished organization is not erased again")
}

func TestPassWithoutStoresStillReports(t *testing.T) {
	t.Parallel()
	core := &fakeCore{pending: []string{firstOrg}}
	worker, err := orgcleanup.New(orgcleanup.Options{Sync: core})
	require.NoError(t, err)

	require.NoError(t, worker.Pass(t.Context()))
	assert.Equal(t, []string{firstOrg}, core.completed, "with search and object storage off there is nothing to remove, and the record is closed")
}

func TestAFailedStepLeavesTheRecordPendingAndTheNextPassFinishesIt(t *testing.T) {
	t.Parallel()
	for name, failing := range map[string]func(*fixture) *recorder{
		"search":      func(env *fixture) *recorder { return env.search },
		"attachments": func(env *fixture) *recorder { return env.attachments },
		"exports":     func(env *fixture) *recorder { return env.exports },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t, firstOrg, secondOrg)
			failing(env).failFor = map[string]error{firstOrg: errDown}

			err := env.worker.Pass(t.Context())
			require.ErrorIs(t, err, errDown)
			assert.Equal(t, []string{secondOrg}, env.core.completed, "the other organization is finished")
			assert.Equal(t, []string{firstOrg}, env.core.pending, "the failed one stays pending")
			assert.Equal(t, map[string]int64{"completed": 1, "failed": 1}, env.counts(t, "concord_inbox_org_cleanups_total", "outcome"))
			assert.Equal(t, map[string]int64{name: 1}, env.counts(t, "concord_inbox_org_cleanup_errors_total", "step"))
			assert.True(t, env.worker.LastSuccess().IsZero(), "a pass with a failure is not a success")

			failing(env).failFor = nil
			require.NoError(t, env.worker.Pass(t.Context()))
			assert.Equal(t, []string{secondOrg, firstOrg}, env.core.completed)
			assert.Empty(t, env.core.pending)
		})
	}
}

func TestAStepFailureStopsLaterStepsOfThatOrganization(t *testing.T) {
	t.Parallel()
	env := newFixture(t, firstOrg)
	env.search.failFor = map[string]error{firstOrg: errDown}

	require.Error(t, env.worker.Pass(t.Context()))
	assert.Empty(t, env.attachments.erased)
	assert.Empty(t, env.exports.erased)
}

func TestCoreFailuresAreCountedAndRetried(t *testing.T) {
	t.Parallel()
	env := newFixture(t, firstOrg)
	env.core.listErr = connect.NewError(connect.CodeUnavailable, errDown)
	require.Error(t, env.worker.Pass(t.Context()))
	assert.Equal(t, map[string]int64{"list": 1}, env.counts(t, "concord_inbox_org_cleanup_errors_total", "step"))
	assert.Equal(t, map[string]int64{"core_unavailable": 1}, env.counts(t, "concord_inbox_org_cleanup_errors_total", "error_class"))

	env.core.listErr, env.core.completeErr = nil, errDown
	require.ErrorIs(t, env.worker.Pass(t.Context()), errDown)
	assert.Equal(t, int64(1), env.counts(t, "concord_inbox_org_cleanup_errors_total", "step")["complete"])
	assert.Equal(t, []string{firstOrg}, env.core.pending, "an unreported cleanup stays pending")

	env.core.completeErr = nil
	require.NoError(t, env.worker.Pass(t.Context()))
	assert.Equal(t, []string{firstOrg}, env.core.completed, "the removals are repeated, which is harmless")
}

func TestAPassStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	env := newFixture(t, firstOrg, secondOrg)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, env.worker.Pass(ctx), context.Canceled)
	assert.Empty(t, env.search.erased)
}

func TestRunPassesUntilTheContextEnds(t *testing.T) {
	t.Parallel()
	core := &fakeCore{pending: []string{firstOrg}}
	waits := 0
	ctx, cancel := context.WithCancel(t.Context())
	worker, err := orgcleanup.New(orgcleanup.Options{
		Sync: core, Interval: time.Minute,
		Wait: func(_ context.Context, d time.Duration) error {
			waits++
			assert.InDelta(t, float64(time.Minute), float64(d), float64(time.Minute)/10+1, "the wait is the interval, jittered by 10%")
			if waits == 2 {
				cancel()
				return context.Canceled
			}
			return nil
		},
	})
	require.NoError(t, err)

	worker.Run(ctx)
	assert.Equal(t, 2, waits)
	assert.Equal(t, []string{firstOrg}, core.completed)
}

func TestLagGrowsUntilAPassSucceeds(t *testing.T) {
	t.Parallel()
	env := newFixture(t, firstOrg)
	env.search.failFor = map[string]error{firstOrg: errDown}
	require.Error(t, env.worker.Pass(t.Context()))
	env.clock.Advance(time.Hour)
	assert.InDelta(t, time.Hour.Seconds(), env.lag(t), 1, "no success yet: the lag counts from the start")

	env.search.failFor = nil
	require.NoError(t, env.worker.Pass(t.Context()))
	assert.Zero(t, env.lag(t))
}

// lag reads concord_inbox_org_cleanup_lag_seconds.
func (f *fixture) lag(t *testing.T) float64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, f.reader.Collect(t.Context(), &collected))
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name == "concord_inbox_org_cleanup_lag_seconds" {
				return m.Data.(metricdata.Gauge[float64]).DataPoints[0].Value
			}
		}
	}
	require.Fail(t, "the lag gauge is not exported")
	return 0
}
