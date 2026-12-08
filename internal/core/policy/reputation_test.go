package policy_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

type fakeReputation struct {
	breakers  map[string]model.Breaker
	err       error
	refuse    bool
	admitErr  error
	admitted  int
	admitCall int
}

func (f *fakeReputation) Breaker(_ context.Context, s model.ReputationSubject) (model.Breaker, error) {
	if f.err != nil {
		return model.Breaker{}, f.err
	}
	if b, ok := f.breakers[s.Key()]; ok {
		return b, nil
	}
	return model.ClosedBreaker(s), nil
}

func (f *fakeReputation) AdmitVolume(_ context.Context, _ model.OrgID, n int) (bool, error) {
	f.admitCall++
	if f.admitErr != nil {
		return false, f.admitErr
	}
	if f.refuse {
		return false, nil
	}
	f.admitted += n
	return true, nil
}

type fakeWarmup struct {
	cap     int
	limited bool
	err     error
	pools   []string
}

func (f *fakeWarmup) DailyCap(_ context.Context, pool string) (int, bool, error) {
	f.pools = append(f.pools, pool)
	return f.cap, f.limited, f.err
}

func openBreaker(s model.ReputationSubject, cause model.BreakerCause, until time.Time, review bool) model.Breaker {
	return model.Breaker{
		Subject: s, State: model.BreakerOpen, Cause: cause, Since: t0.Add(-time.Minute),
		CooldownUntil: until, ReviewRequired: review, Trips: 1,
	}
}

func TestNewRequiresReputationDeps(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*policy.Deps){
		"reputation": func(d *policy.Deps) { d.Reputation = nil },
		"warmup":     func(d *policy.Deps) { d.Warmup = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newEnv().deps()
			mod(&d)
			_, err := policy.New(d, policy.Config{}, clock.NewManual(t0))
			require.Error(t, err)
		})
	}
}

func TestBreakerGate(t *testing.T) {
	t.Parallel()
	tx := model.StreamTransactional
	cases := []struct {
		name      string
		breaker   model.Breaker
		err       error
		want      reason.Reason
		retry     string
		scope     string
		cause     string
		inMessage string
	}{
		{name: "closed passes"},
		{
			name:    "org stream open",
			breaker: openBreaker(model.OrgSubject(orgID, tx), model.CauseHardBounceRate, t0.Add(10*time.Minute), false),
			want:    reason.SendingPaused, retry: "600", scope: "organization", cause: "hard_bounce_rate",
			inMessage: "transactional stream",
		},
		{
			name:    "domain stream open",
			breaker: openBreaker(model.DomainSubject(orgID, domID, tx), model.CauseComplaintRate, t0.Add(time.Hour), false),
			want:    reason.SendingPaused, retry: "3600", scope: "domain", cause: "complaint_rate", inMessage: "acme.com",
		},
		{
			name:    "volume hold for review",
			breaker: openBreaker(model.VolumeSubject(orgID), model.CauseVolumeSpike, t0.Add(-time.Hour), true),
			want:    reason.SendingPaused, retry: "3600", scope: "volume", cause: "volume_spike", inMessage: "held for review",
		},
		{
			name:    "other stream open passes",
			breaker: openBreaker(model.OrgSubject(orgID, model.StreamMarketing), model.CauseComplaintRate, t0.Add(time.Hour), false),
		},
		{
			name:    "open past cool-down passes at the reduced rate",
			breaker: openBreaker(model.OrgSubject(orgID, tx), model.CauseHardBounceRate, t0.Add(-time.Minute), false),
		},
		{name: "store down fails closed", err: errBoom, want: reason.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv()
			e.rep.err = tc.err
			if tc.breaker.State != "" {
				e.rep.breakers[tc.breaker.Subject.Key()] = tc.breaker
			}
			d, err := e.engine(t).Evaluate(t.Context(), input())
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, 2, d.AcceptedCount())
				return
			}
			rej := requireReason(t, err, tc.want)
			assert.Zero(t, e.scanner.calls, "a paused message is not scanned")
			assert.Zero(t, e.rep.admitCall, "a paused message spends no volume")
			if tc.retry != "" {
				assert.Equal(t, tc.retry, rej.Metadata["retry_after"])
				assert.Equal(t, tc.scope, rej.Metadata["breaker_scope"])
				assert.Equal(t, tc.cause, rej.Metadata["breaker_cause"])
				assert.Contains(t, rej.Message, tc.inMessage)
				assert.NotContains(t, rej.Message, "ana@")
			}
		})
	}
}

func TestBreakerProbeRate(t *testing.T) {
	t.Parallel()
	for name, state := range map[string]model.Breaker{
		"half-open": {
			Subject: model.DomainSubject(orgID, domID, model.StreamTransactional), State: model.BreakerHalfOpen,
			Cause: model.CauseHardBounceRate,
		},
		"open past cool-down": openBreaker(model.OrgSubject(orgID, model.StreamTransactional),
			model.CauseComplaintRate, t0.Add(-time.Second), false),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv()
			e.cfg.HalfOpenHourlyLimit = 3
			e.rep.breakers[state.Subject.Key()] = state
			en := e.engine(t)
			_, err := en.Evaluate(t.Context(), input())
			require.NoError(t, err)
			_, err = en.Evaluate(t.Context(), input())
			rej := requireReason(t, err, reason.SendingPaused)
			assert.Contains(t, rej.Message, "reduced sending rate")
			assert.NotEmpty(t, rej.Metadata["retry_after"])
			assert.Equal(t, 2, e.rep.admitted, "the refused message spends no volume")

			in := input()
			in.Stream = model.StreamMarketing
			in.ListUnsubscribe = "<https://u.acme.com/x>, <mailto:u@acme.com>"
			in.ListUnsubscribePost = policy.OneClickValue
			_, err = en.Evaluate(t.Context(), in)
			require.NoError(t, err, "the other stream is not throttled")
		})
	}
}

func TestBreakerProbeDefaultLimit(t *testing.T) {
	t.Parallel()
	e := newEnv()
	e.rep.breakers[model.OrgSubject(orgID, model.StreamTransactional).Key()] = model.Breaker{
		Subject: model.OrgSubject(orgID, model.StreamTransactional), State: model.BreakerHalfOpen,
	}
	in := input()
	in.Recipients = make([]string, policy.DefaultHalfOpenHourlyLimit+1)
	for i := range in.Recipients {
		in.Recipients[i] = "r" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + "@example.org"
	}
	e.orgs.org.DailySendQuota = 10000
	_, err := e.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.SendingPaused)
}

func TestAnomalyGate(t *testing.T) {
	t.Parallel()
	t.Run("counts accepted recipients", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		e.sups.list["bob@example.net"] = true
		_, err := e.engine(t).Evaluate(t.Context(), input())
		require.NoError(t, err)
		assert.Equal(t, 1, e.rep.admitted)
	})
	t.Run("spike holds for review", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		e.rep.refuse = true
		_, err := e.engine(t).Evaluate(t.Context(), input())
		rej := requireReason(t, err, reason.SendingPaused)
		assert.Equal(t, "3600", rej.Metadata["retry_after"])
		assert.Equal(t, "volume", rej.Metadata["breaker_scope"])
		assert.Equal(t, "volume_spike", rej.Metadata["breaker_cause"])
		assert.Empty(t, e.warmup.pools, "a held message spends no warmup cap")
	})
	t.Run("detector down fails closed", func(t *testing.T) {
		t.Parallel()
		e := newEnv()
		e.rep.admitErr = errBoom
		_, err := e.engine(t).Evaluate(t.Context(), input())
		requireReason(t, err, reason.Unavailable)
	})
}

func warmupInput(rcpts ...string) policy.Input {
	in := input()
	in.Recipients = rcpts
	return in
}

func TestWarmupGate(t *testing.T) {
	t.Parallel()
	untilMidnight := "50400" // t0 is 10:00 UTC
	cases := []struct {
		name    string
		warmup  fakeWarmup
		limiter bool
		sends   [][]string
		want    reason.Reason
		retry   string
	}{
		{name: "unmanaged pool", warmup: fakeWarmup{}, sends: [][]string{{"a@gmail.com", "b@gmail.com"}}},
		{
			name: "within cap per family", warmup: fakeWarmup{cap: 2, limited: true},
			sends: [][]string{{"a@gmail.com", "b@outlook.com"}, {"c@gmail.com", "d@yahoo.com"}},
		},
		{
			name: "family cap reached defers to tomorrow", warmup: fakeWarmup{cap: 2, limited: true},
			sends: [][]string{{"a@gmail.com", "b@gmail.com"}, {"c@gmail.com"}}, want: reason.RateLimited, retry: untilMidnight,
		},
		{
			name: "message over the cap", warmup: fakeWarmup{cap: 1, limited: true},
			sends: [][]string{{"a@gmail.com", "b@gmail.com"}}, want: reason.RateLimited, retry: untilMidnight,
		},
		{
			name: "no sendable IP", warmup: fakeWarmup{cap: 0, limited: true},
			sends: [][]string{{"a@gmail.com"}}, want: reason.RateLimited, retry: "3600",
		},
		{
			name: "inventory unavailable", warmup: fakeWarmup{err: errBoom},
			sends: [][]string{{"a@gmail.com"}}, want: reason.Unavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv()
			*e.warmup = tc.warmup
			en := e.engine(t)
			var err error
			for _, rc := range tc.sends {
				_, err = en.Evaluate(t.Context(), warmupInput(rc...))
				if err != nil {
					break
				}
			}
			assert.Equal(t, model.PoolTx, e.warmup.pools[0])
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			rej := requireReason(t, err, tc.want)
			if tc.retry != "" {
				assert.Equal(t, tc.retry, rej.Metadata["retry_after"])
			}
			assert.NotContains(t, rej.Message, "@")
		})
	}
}

func TestWarmupGateLimiterDown(t *testing.T) {
	t.Parallel()
	e := newEnv()
	e.warmup.cap, e.warmup.limited = 10, true
	gate := policy.WarmupGate{Warmup: e.warmup, Limiter: errLimiter{}}
	ev := &policy.Evaluation{Organization: e.orgs.org, Input: input(), Now: t0}
	requireReason(t, gate.Check(t.Context(), ev), reason.Unavailable)
}

func TestWarmupPoolByTier(t *testing.T) {
	t.Parallel()
	for tier, want := range map[model.TrustTier]string{
		model.TrustProbation:           model.PoolProbation,
		model.TrustVerified:            model.PoolTx,
		model.TrustEnterpriseDedicated: model.PoolDedicatedPrefix + string(orgID),
	} {
		t.Run(string(tier), func(t *testing.T) {
			t.Parallel()
			e := newEnv()
			e.orgs.org.TrustTier = tier
			e.warmup.limited, e.warmup.cap = true, 100
			_, err := e.engine(t).Evaluate(t.Context(), input())
			require.NoError(t, err)
			assert.Equal(t, []string{want}, e.warmup.pools)
		})
	}
}
