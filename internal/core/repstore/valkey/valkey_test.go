package valkey_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	ratevalkey "github.com/meghrazchi/concord/internal/core/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/core/repstore/valkey"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

var now = time.Date(2026, 3, 1, 10, 30, 0, 0, time.UTC)

// newStore returns a store on its own limiter (one replica) at addr.
func newStore(t *testing.T, addr string) *valkey.Store {
	t.Helper()
	l, err := ratevalkey.New(ratevalkey.Config{URL: "valkey://" + addr, Timeout: 5 * time.Second}, clock.NewManual(now))
	require.NoError(t, err)
	t.Cleanup(l.Close)
	s, err := valkey.New(l, "")
	require.NoError(t, err)
	return s
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunReputationStoreSuite(t, func(t *testing.T) (ports.ReputationStore, ports.ReputationStore) {
		t.Helper()
		addr := miniredis.RunT(t).Addr()
		return newStore(t, addr), newStore(t, addr)
	})
}

func TestNew(t *testing.T) {
	t.Parallel()
	_, err := valkey.New(nil, "")
	require.Error(t, err)
}

func TestKeysExpire(t *testing.T) {
	t.Parallel()
	server := miniredis.RunT(t)
	store := newStore(t, server.Addr())
	ctx := t.Context()
	org := model.NewOrgID(model.UUID{1})
	subj := model.OrgSubject(org, model.StreamMarketing)
	require.NoError(t, store.AddOutcomes(ctx, subj, now, model.OutcomeCounts{Delivered: 1}))
	_, _, err := store.AdmitVolume(ctx, org, now, 1, 0)
	require.NoError(t, err)
	minute := "rep:c:" + subj.Key() + ":m:" + itoa(now.Truncate(time.Minute).Unix())
	hour := "rep:c:" + subj.Key() + ":h:" + itoa(now.Truncate(time.Hour).Unix())
	vol := "rep:v:" + string(org) + ":" + itoa(now.Truncate(time.Hour).Unix())
	for _, k := range []string{minute, hour, vol} {
		assert.True(t, server.Exists(k), k)
	}
	// miniredis measures expiry against its own clock.
	server.SetTime(now)
	server.FastForward(ports.ReputationMinuteRetention + time.Minute)
	assert.False(t, server.Exists(minute))
	assert.True(t, server.Exists(hour))
	server.FastForward(ports.ReputationHourRetention)
	assert.False(t, server.Exists(hour))
	server.FastForward(ports.ReputationVolumeRetention)
	assert.False(t, server.Exists(vol))

	// A closed breaker expires; an open one persists.
	_, ok, err := store.SwapBreaker(ctx, model.ClosedBreaker(subj))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Positive(t, server.TTL("rep:b:"+subj.Key()))
	b, err := store.GetBreaker(ctx, subj)
	require.NoError(t, err)
	b.State = model.BreakerOpen
	_, ok, err = store.SwapBreaker(ctx, b)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Zero(t, server.TTL("rep:b:"+subj.Key()))
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestMalformedStateFailsClosed(t *testing.T) {
	t.Parallel()
	m := miniredis.RunT(t)
	store := newStore(t, m.Addr())
	ctx := t.Context()
	subj := model.VolumeSubject(model.NewOrgID(model.UUID{1}))
	m.HSet("rep:b:"+subj.Key(), "s", "{not json", "v", "1")
	_, err := store.GetBreaker(ctx, subj)
	require.ErrorIs(t, err, model.ErrUnavailable)
	m.HSet("rep:b:"+subj.Key(), "s", `{"state":"melting"}`, "v", "1")
	_, err = store.GetBreaker(ctx, subj)
	require.ErrorIs(t, err, model.ErrUnavailable)
	m.HSet("rep:b:"+subj.Key(), "s", `{"state":"open"}`, "v", "x")
	_, err = store.GetBreaker(ctx, subj)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.ListBreakers(ctx, subj.OrgID)
	require.NoError(t, err, "a subject without a set entry is not listed")
}

func TestServerDownIsUnavailable(t *testing.T) {
	t.Parallel()
	store := newStore(t, testnet.DeadAddr(t))
	ctx := t.Context()
	org := model.NewOrgID(model.UUID{1})
	subj := model.OrgSubject(org, model.StreamTransactional)
	require.ErrorIs(t, store.AddOutcomes(ctx, subj, now, model.OutcomeCounts{}), model.ErrUnavailable)
	_, err := store.Counts(ctx, subj, now, time.Hour)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.GetBreaker(ctx, subj)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = store.SwapBreaker(ctx, model.ClosedBreaker(subj))
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.ListBreakers(ctx, org)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.DueBreakers(ctx, now, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = store.AdmitVolume(ctx, org, now, 1, 0)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = store.HourlyVolumes(ctx, org, now.Add(-time.Hour), now)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

// failRunner returns a plain error, as a runner that does not classify it.
type failRunner struct{}

func (failRunner) Run(context.Context, func(context.Context, vk.Client) error) error {
	return errors.New("boom")
}

func TestUnclassifiedErrorsAreUnavailable(t *testing.T) {
	t.Parallel()
	s, err := valkey.New(failRunner{}, "x:")
	require.NoError(t, err)
	_, err = s.DueBreakers(t.Context(), now, 1)
	require.ErrorIs(t, err, model.ErrUnavailable)
}
