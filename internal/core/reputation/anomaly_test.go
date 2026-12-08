package reputation_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/reputation"
)

func TestP95AndAnomalyLimit(t *testing.T) {
	t.Parallel()
	assert.Zero(t, reputation.P95(nil))
	assert.Equal(t, int64(7), reputation.P95([]int64{7}))
	vals := make([]int64, 100)
	for i := range vals {
		vals[i] = int64(100 - i)
	}
	assert.Equal(t, int64(95), reputation.P95(vals))
	assert.Equal(t, []int64{100, 99}, vals[:2], "the input is not reordered")
	assert.Equal(t, int64(1000), reputation.AnomalyLimit(nil, 5, 1000))
	assert.Equal(t, int64(475), reputation.AnomalyLimit(vals, 5, 10))
	assert.Equal(t, int64(143), reputation.AnomalyLimit(vals, 1.5, 10))
}

func TestAnomalyHoldsAtTheFloor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ok, err := f.svc.AdmitVolume(ctx, orgID, 900)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = f.svc.AdmitVolume(ctx, orgID, 101)
	require.NoError(t, err)
	assert.False(t, ok)
	b := f.breaker(t, model.VolumeSubject(orgID))
	assert.Equal(t, model.BreakerOpen, b.State)
	assert.True(t, b.ReviewRequired)
	assert.Equal(t, model.CauseVolumeSpike, b.Cause)
	assert.Equal(t, []string{"circuit_breaker.volume.tripped/SENDING_PAUSED"}, f.actions(t))

	ok, err = f.svc.AdmitVolume(ctx, orgID, 200)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Len(t, f.actions(t), 1, "a held organization is held once")

	_, err = f.svc.AdmitVolume(ctx, orgID, 0)
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestAnomalyReleaseExempts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	ok, err := f.svc.AdmitVolume(ctx, orgID, 1001)
	require.NoError(t, err)
	require.False(t, ok)
	f.clk.Advance(time.Minute)
	b, err := f.svc.Reset(ctx, model.VolumeSubject(orgID), 2*time.Hour)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(time.Minute+2*time.Hour), b.ExemptUntil)
	ok, err = f.svc.AdmitVolume(ctx, orgID, 50000)
	require.NoError(t, err)
	assert.True(t, ok, "the exemption suspends the detector")

	f.clk.Advance(3 * time.Hour)
	ok, err = f.svc.AdmitVolume(ctx, orgID, 50000)
	require.NoError(t, err)
	assert.False(t, ok, "past the exemption, the baseline applies again")
	assert.Equal(t, []string{
		"circuit_breaker.volume.tripped/SENDING_PAUSED", "circuit_breaker.volume.reset/OK",
		"circuit_breaker.volume.tripped/SENDING_PAUSED",
	}, f.actions(t))
}

func TestAnomalyFollowsBaseline(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	for h := 1; h <= 20; h++ {
		ok, _, err := f.rep.AdmitVolume(ctx, orgID, t0.Add(-time.Duration(h)*time.Hour), 1000, 0)
		require.NoError(t, err)
		require.True(t, ok)
	}
	ok, err := f.svc.AdmitVolume(ctx, orgID, 4500)
	require.NoError(t, err)
	assert.True(t, ok, "within 5x the p95 of 1,000")
	ok, err = f.svc.AdmitVolume(ctx, orgID, 501)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestAnomalyBaselineFailure(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	svc := f.serviceOver(t, &flakyStore{ReputationStore: f.rep, failVolumes: true})
	_, err := svc.AdmitVolume(t.Context(), orgID, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestStatus(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	f.observe(t, bounces(200, 10))
	ok, err := f.svc.AdmitVolume(ctx, orgID, 40)
	require.NoError(t, err)
	require.True(t, ok)

	_, err = f.svc.Status(ctx, model.Principal{})
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = f.svc.Status(ctx, model.Principal{OrgID: orgID, Scopes: []model.Scope{model.ScopeSendTx}})
	require.ErrorIs(t, err, model.ErrPermissionDenied)

	r, err := f.svc.Status(ctx, model.Principal{OrgID: orgID, Scopes: []model.Scope{model.ScopeAnalyticsRead}})
	require.NoError(t, err)
	require.Len(t, r.Subjects, 4)
	assert.Equal(t, model.BreakerOpen, r.Subjects[0].Breaker.State)
	assert.Equal(t, int64(200), r.Subjects[0].Short.Attempts())
	assert.Equal(t, int64(200), r.Subjects[0].Long.Attempts())
	assert.Equal(t, model.BreakerClosed, r.Subjects[1].Breaker.State)
	assert.Equal(t, model.StreamMarketing, r.Subjects[1].Breaker.Subject.Stream)
	assert.Equal(t, "acme.com", r.Subjects[2].DomainName)
	assert.Equal(t, model.BreakerOpen, r.Subjects[2].Breaker.State)
	assert.Equal(t, model.BreakerClosed, r.Volume.State)
	assert.Equal(t, int64(40), r.HourVolume)
	assert.Equal(t, int64(reputation.DefaultAnomalyFloor), r.VolumeLimit)
	assert.InDelta(t, reputation.DefaultBounceTrip, r.Thresholds.BounceTrip, 1e-12)
	assert.Equal(t, t0, r.At)

	_, err = f.svc.Reset(ctx, model.VolumeSubject(orgID), 0)
	require.NoError(t, err)
	r, err = f.svc.Status(ctx, model.Principal{OrgID: orgID, Scopes: []model.Scope{model.ScopeAnalyticsRead}})
	require.NoError(t, err)
	assert.Zero(t, r.VolumeLimit, "no limit while exempt")
}

func TestStatusFailures(t *testing.T) {
	t.Parallel()
	p := model.Principal{OrgID: orgID, Scopes: []model.Scope{model.ScopeAnalyticsRead}}
	f := newFixture(t)
	for name, st := range map[string]*flakyStore{
		"counts":  {ReputationStore: f.rep, failList: true},
		"volumes": {ReputationStore: f.rep, failVolumes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := f.serviceOver(t, st).Status(t.Context(), p)
			require.ErrorIs(t, err, model.ErrUnavailable)
		})
	}
	noDomains, err := reputation.New(reputation.Deps{
		Store: f.rep, Tx: f.db, IDs: idgen.New(f.clk), Clock: f.clk, Logger: slog.New(slog.DiscardHandler),
	}, reputation.Config{})
	require.NoError(t, err)
	_, err = noDomains.Status(t.Context(), p)
	require.ErrorIs(t, err, model.ErrUnavailable)
}
