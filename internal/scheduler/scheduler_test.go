package scheduler_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/scheduler"
)

var token = strings.Repeat("s", 40)

// fakeCore stands in for SchedulerService.
type fakeCore struct {
	mu       sync.Mutex
	claims   [][]*corev1.ScheduleClaim // answers of successive claims
	claimErr error
	limits   []int32
	executed []int64 // epochs
	renewed  atomic.Int32

	execute func(ctx context.Context, req *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error)
	renew   func(ctx context.Context) error
}

func (f *fakeCore) ClaimDueSchedules(_ context.Context, req *connect.Request[corev1.ClaimDueSchedulesRequest]) (*connect.Response[corev1.ClaimDueSchedulesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limits = append(f.limits, req.Msg.GetLimit())
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	var claims []*corev1.ScheduleClaim
	if len(f.claims) > 0 {
		claims, f.claims = f.claims[0], f.claims[1:]
	}
	return connect.NewResponse(&corev1.ClaimDueSchedulesResponse{Claims: claims}), nil
}

func (f *fakeCore) ExecuteScheduleRun(ctx context.Context, req *connect.Request[corev1.ExecuteScheduleRunRequest]) (*connect.Response[corev1.ExecuteScheduleRunResponse], error) {
	f.mu.Lock()
	f.executed = append(f.executed, req.Msg.GetLeaseEpoch())
	f.mu.Unlock()
	if f.execute != nil {
		res, err := f.execute(ctx, req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(res), nil
	}
	return connect.NewResponse(&corev1.ExecuteScheduleRunResponse{Outcome: corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_SENT, SentCount: 1}), nil
}

func (f *fakeCore) RenewScheduleLease(ctx context.Context, _ *connect.Request[corev1.RenewScheduleLeaseRequest]) (*connect.Response[corev1.RenewScheduleLeaseResponse], error) {
	f.renewed.Add(1)
	if f.renew != nil {
		if err := f.renew(ctx); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(&corev1.RenewScheduleLeaseResponse{}), nil
}

func (f *fakeCore) executedEpochs() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.executed...)
}

func claimOf(epoch int64) *corev1.ScheduleClaim {
	return &corev1.ScheduleClaim{
		OrgId: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2A", ScheduleId: "sch_01JE5Z3W3Q8V7K2N4M6P8R0T2A", LeaseEpoch: epoch,
		DueTime: timestamppb.New(time.Now().Add(-time.Second)),
	}
}

func testConfig() scheduler.Config {
	return scheduler.Config{
		PollInterval: time.Second, PollJitter: 0, ClaimBatch: 10, Concurrency: 4, RunTimeout: 5 * time.Minute,
		RenewInterval: 30 * time.Second, CallTimeout: 10 * time.Second, ShutdownGrace: 20 * time.Second,
	}
}

func newScheduler(t *testing.T, core scheduler.Core, mutate ...func(*scheduler.Config)) *scheduler.Scheduler {
	t.Helper()
	cfg := testConfig()
	for _, change := range mutate {
		change(&cfg)
	}
	instance, err := scheduler.New(scheduler.Options{Core: core, Config: cfg, Logger: slog.New(slog.DiscardHandler), Meter: noop.NewMeterProvider().Meter("test")})
	require.NoError(t, err)
	return instance
}

func TestNewRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := scheduler.New(scheduler.Options{})
	require.Error(t, err)
}

func TestARunIsExecutedUnderTheEpochOfItsClaim(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(7)}}}
		instance := newScheduler(t, core)
		instance.Start(t.Context())

		time.Sleep(3 * time.Second)

		assert.Equal(t, []int64{7}, core.executedEpochs())
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestTheLeaseIsRenewedWhileARunLasts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}}}
		core.execute = func(ctx context.Context, _ *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			select {
			case <-time.After(95 * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &corev1.ExecuteScheduleRunResponse{Outcome: corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_SENT}, nil
		}
		instance := newScheduler(t, core)
		instance.Start(t.Context())

		time.Sleep(100 * time.Second)

		assert.Equal(t, int32(3), core.renewed.Load(), "renewals at 30, 60 and 90 seconds")
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestARunIsAbortedWhenItsLeaseGoesStale(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}}}
		aborted := make(chan struct{})
		core.execute = func(ctx context.Context, _ *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			<-ctx.Done()
			close(aborted)
			return nil, ctx.Err()
		}
		core.renew = func(context.Context) error { return reason.NewError(reason.LeaseStale, "", nil) }
		instance := newScheduler(t, core)
		instance.Start(t.Context())

		time.Sleep(40 * time.Second)

		select {
		case <-aborted:
		default:
			t.Fatal("the run was not aborted by the stale renewal")
		}
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestAStaleExecuteAnswerDropsTheRunWithoutRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}}}
		core.execute = func(context.Context, *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			return nil, reason.NewError(reason.LeaseStale, "", nil)
		}
		instance := newScheduler(t, core)
		instance.Start(t.Context())

		time.Sleep(10 * time.Second)

		assert.Len(t, core.executedEpochs(), 1)
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestAClaimNeverAsksForMoreThanTheFreeSlots(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1), claimOf(2), claimOf(3)}}}
		core.execute = func(ctx context.Context, _ *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return &corev1.ExecuteScheduleRunResponse{}, nil
		}
		instance := newScheduler(t, core, func(cfg *scheduler.Config) { cfg.Concurrency = 4 })
		instance.Start(t.Context())

		time.Sleep(3 * time.Second)
		close(release)
		synctest.Wait()

		core.mu.Lock()
		limits := append([]int32(nil), core.limits...)
		core.mu.Unlock()
		require.GreaterOrEqual(t, len(limits), 2)
		assert.Equal(t, int32(4), limits[0])
		assert.Equal(t, int32(1), limits[1], "three runs hold three of the four slots")
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestNoClaimIsMadeWhileEverySlotIsBusy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}}}
		core.execute = func(ctx context.Context, _ *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		instance := newScheduler(t, core, func(cfg *scheduler.Config) { cfg.Concurrency = 1 })
		instance.Start(t.Context())

		time.Sleep(10 * time.Second)

		core.mu.Lock()
		claims := len(core.limits)
		core.mu.Unlock()
		assert.Equal(t, 1, claims)
		require.Error(t, instance.Shutdown(t.Context()), "the stuck run is cut short")
	})
}

func TestReadinessFollowsTheClaims(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claimErr: reason.NewError(reason.Unavailable, "", nil)}
		instance := newScheduler(t, core)
		instance.Start(t.Context())
		require.NoError(t, instance.Ready(t.Context()))

		time.Sleep(5 * time.Second)
		require.Error(t, instance.Ready(t.Context()), "three claims in a row failed")

		core.mu.Lock()
		core.claimErr = nil
		core.mu.Unlock()
		time.Sleep(2 * time.Second)
		require.NoError(t, instance.Ready(t.Context()))
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestShutdownBeforeStartIsHarmless(t *testing.T) {
	t.Parallel()
	require.NoError(t, newScheduler(t, &fakeCore{}).Shutdown(t.Context()))
}

func TestShutdownWaitsForARunInFlight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}}}
		finished := false
		core.execute = func(context.Context, *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			time.Sleep(10 * time.Second)
			finished = true
			return &corev1.ExecuteScheduleRunResponse{}, nil
		}
		instance := newScheduler(t, core)
		instance.Start(t.Context())
		time.Sleep(2 * time.Second)

		require.NoError(t, instance.Shutdown(t.Context()))

		assert.True(t, finished, "the run completed inside the grace period")
	})
}

func TestARunFailureIsLoggedAndTheLoopGoesOn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{claims: [][]*corev1.ScheduleClaim{{claimOf(1)}, {claimOf(2)}}}
		core.execute = func(_ context.Context, req *corev1.ExecuteScheduleRunRequest) (*corev1.ExecuteScheduleRunResponse, error) {
			if req.GetLeaseEpoch() == 1 {
				return nil, errors.New("boom")
			}
			return &corev1.ExecuteScheduleRunResponse{}, nil
		}
		instance := newScheduler(t, core)
		instance.Start(t.Context())

		time.Sleep(5 * time.Second)

		assert.Equal(t, []int64{1, 2}, core.executedEpochs())
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestPollsAreSpreadByTheJitter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := &fakeCore{}
		instance, err := scheduler.New(scheduler.Options{
			Core: core, Config: func() scheduler.Config { c := testConfig(); c.PollJitter = 0.5; return c }(),
			Logger: slog.New(slog.DiscardHandler), Meter: noop.NewMeterProvider().Meter("test"), Random: func() float64 { return 1 },
		})
		require.NoError(t, err)
		instance.Start(t.Context())

		time.Sleep(10 * time.Second)

		core.mu.Lock()
		polls := len(core.limits)
		core.mu.Unlock()
		// A wait of 1.5 s after the first poll at t=0: polls at 0, 1.5, 3, ... 9.
		assert.Equal(t, 7, polls)
		require.NoError(t, instance.Shutdown(t.Context()))
	})
}

func TestConfigDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	load := func(extra map[string]string) (scheduler.Config, error) {
		environ := map[string]string{"CONCORD_SERVICE_NAME": scheduler.ServiceName, "CONCORD_CORE_URL": "http://core:8080", "CONCORD_SCHEDULER_TOKEN": token}
		for k, v := range extra {
			environ[k] = v
		}
		var cfg scheduler.Config
		err := config.Load(&cfg, config.WithEnvironment(environ))
		return cfg, err
	}
	cfg, err := load(nil)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Second, cfg.PollInterval)
	assert.Equal(t, 8, cfg.Concurrency)

	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"core url":       {map[string]string{"CONCORD_CORE_URL": "core:8080"}, "CONCORD_CORE_URL"},
		"token":          {map[string]string{"CONCORD_SCHEDULER_TOKEN": "short"}, "CONCORD_SCHEDULER_TOKEN"},
		"jitter":         {map[string]string{"CONCORD_SCHEDULER_POLL_JITTER": "1.5"}, "CONCORD_SCHEDULER_POLL_JITTER"},
		"batch":          {map[string]string{"CONCORD_SCHEDULER_CLAIM_BATCH": "500"}, "CONCORD_SCHEDULER_CLAIM_BATCH"},
		"concurrency":    {map[string]string{"CONCORD_SCHEDULER_CONCURRENCY": "0"}, "CONCORD_SCHEDULER_CONCURRENCY"},
		"poll interval":  {map[string]string{"CONCORD_SCHEDULER_POLL_INTERVAL": "1ms"}, "CONCORD_SCHEDULER_POLL_INTERVAL"},
		"run timeout":    {map[string]string{"CONCORD_SCHEDULER_RUN_TIMEOUT": "10s"}, "CONCORD_SCHEDULER_RUN_TIMEOUT"},
		"renew interval": {map[string]string{"CONCORD_SCHEDULER_RENEW_INTERVAL": "10m"}, "CONCORD_SCHEDULER_RENEW_INTERVAL"},
		"shutdown grace": {map[string]string{"CONCORD_SCHEDULER_SHUTDOWN_GRACE": "0s"}, "CONCORD_SCHEDULER_SHUTDOWN_GRACE"},
		"call timeout":   {map[string]string{"CONCORD_SCHEDULER_CALL_TIMEOUT": "1h"}, "CONCORD_SCHEDULER_CALL_TIMEOUT"},
	} {
		_, err := load(tc.env)
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), token, name)
	}
}
