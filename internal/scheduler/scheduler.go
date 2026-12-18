package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/metric"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// failedPollsBeforeNotReady is how many claim calls in a row may fail before
// the replica reports itself not ready.
const failedPollsBeforeNotReady = 3

// Options are the dependencies of a Scheduler.
type Options struct {
	// Core is the SchedulerService client.
	Core Core
	// Config is the validated configuration.
	Config Config
	// Logger receives operational logs: schedule IDs and reason codes,
	// never recipients, subjects or content.
	Logger *slog.Logger
	// Meter creates the instruments.
	Meter metric.Meter
	// Now is the time source (nil: time.Now).
	Now func() time.Time
	// Random returns a number in [0, 1) for the poll jitter (nil:
	// math/rand/v2).
	Random func() float64
}

// Scheduler claims due schedules and runs them. It is safe for concurrent
// use; Start and Shutdown are called once.
type Scheduler struct {
	core    Core
	cfg     Config
	log     *slog.Logger
	metrics metrics
	now     func() time.Time
	random  func() float64

	inFlight    atomic.Int32
	failedPolls atomic.Int32
	runs        sync.WaitGroup

	// pollCancel stops the poll loop; runCancel aborts the runs when the
	// grace period of a shutdown ends.
	pollCancel context.CancelFunc
	runCancel  context.CancelFunc
	loopDone   chan struct{}
}

// New returns a Scheduler.
func New(opts Options) (*Scheduler, error) {
	if opts.Core == nil || opts.Logger == nil || opts.Meter == nil {
		return nil, errors.New("scheduler: a core client, a logger and a meter are required")
	}
	instruments, err := newMetrics(opts.Meter)
	if err != nil {
		return nil, err
	}
	scheduler := &Scheduler{core: opts.Core, cfg: opts.Config, log: opts.Logger, metrics: instruments, now: opts.Now, random: opts.Random}
	if scheduler.now == nil {
		scheduler.now = time.Now
	}
	if scheduler.random == nil {
		scheduler.random = rand.Float64
	}
	return scheduler, nil
}

// Start begins polling; ctx only carries values (the loop stops on
// Shutdown).
func (s *Scheduler) Start(ctx context.Context) {
	background := context.WithoutCancel(ctx)
	pollCtx, pollCancel := context.WithCancel(background)
	runCtx, runCancel := context.WithCancel(background)
	s.pollCancel, s.runCancel = pollCancel, runCancel
	s.loopDone = make(chan struct{})
	go func() {
		defer close(s.loopDone)
		s.loop(pollCtx, runCtx)
	}()
}

// Shutdown stops claiming, then waits for the runs in flight until ctx or
// the configured grace ends; runs cut short are claimed again by another
// replica when their lease ends, and replay safely.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	if s.pollCancel == nil {
		return nil
	}
	s.pollCancel()
	<-s.loopDone
	ctx, cancel := context.WithTimeout(ctx, s.cfg.ShutdownGrace)
	defer cancel()
	drained := make(chan struct{})
	go func() {
		s.runs.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		s.runCancel()
		return nil
	case <-ctx.Done():
		s.runCancel()
		<-drained
		return fmt.Errorf("scheduler: %d runs were cut short; their leases will expire: %w", s.inFlight.Load(), ctx.Err())
	}
}

// Ready reports whether the core answers claims: it fails after
// failedPollsBeforeNotReady failed claims in a row.
func (s *Scheduler) Ready(context.Context) error {
	if failed := s.failedPolls.Load(); failed >= failedPollsBeforeNotReady {
		return fmt.Errorf("scheduler: the last %d claims failed", failed)
	}
	return nil
}

// loop claims, then waits the interval with jitter.
func (s *Scheduler) loop(ctx, runCtx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.poll(ctx, runCtx)
		timer.Reset(s.nextWait())
	}
}

// nextWait is the poll interval spread by the jitter fraction.
func (s *Scheduler) nextWait() time.Duration {
	spread := (2*s.random() - 1) * s.cfg.PollJitter
	return time.Duration(float64(s.cfg.PollInterval) * (1 + spread))
}

// poll claims as many schedules as there are free run slots.
func (s *Scheduler) poll(ctx, runCtx context.Context) {
	free := s.cfg.Concurrency - int(s.inFlight.Load())
	if free <= 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
	defer cancel()
	response, err := s.core.ClaimDueSchedules(callCtx, connect.NewRequest(&corev1.ClaimDueSchedulesRequest{Limit: int32(min(free, s.cfg.ClaimBatch))})) //nolint:gosec // bounded by the claim batch limit
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		s.failedPolls.Add(1)
		s.metrics.polled(ctx, "error")
		s.log.WarnContext(ctx, "claim failed", "reason", reasonOf(err))
		return
	}
	s.failedPolls.Store(0)
	s.metrics.polled(ctx, "ok")
	claims := response.Msg.GetClaims()
	s.metrics.claims.Add(ctx, int64(len(claims)))
	for _, claim := range claims {
		s.inFlight.Add(1)
		s.runs.Add(1)
		go s.run(runCtx, claim)
	}
}

// reasonOf returns the reason code of err, or "unknown".
func reasonOf(err error) string {
	if code, _, ok := reason.FromError(err); ok {
		return string(code)
	}
	return "unknown"
}

// run executes one claim and keeps its lease alive meanwhile.
func (s *Scheduler) run(runCtx context.Context, claim *corev1.ScheduleClaim) {
	defer s.runs.Done()
	defer s.inFlight.Add(-1)
	ctx, cancel := context.WithTimeout(runCtx, s.cfg.RunTimeout)
	defer cancel()
	s.metrics.active.Add(ctx, 1)
	defer s.metrics.active.Add(context.WithoutCancel(ctx), -1)
	if due := claim.GetDueTime(); due != nil {
		s.metrics.started(ctx, s.now().Sub(due.AsTime()))
	}
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		s.keepLeaseAlive(ctx, cancel, claim)
	}()
	response, err := s.core.ExecuteScheduleRun(ctx, connect.NewRequest(&corev1.ExecuteScheduleRunRequest{
		OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch(),
	}))
	cancel()
	<-renewed
	s.finish(context.WithoutCancel(ctx), claim, response, err)
}

// finish records the result of a run.
func (s *Scheduler) finish(ctx context.Context, claim *corev1.ScheduleClaim, response *connect.Response[corev1.ExecuteScheduleRunResponse], err error) {
	switch {
	case err == nil:
		outcome := outcomeName(response.Msg.GetOutcome())
		s.metrics.ran(ctx, outcome)
		s.log.InfoContext(ctx, "run finished", "schedule_id", claim.GetScheduleId(), "outcome", outcome,
			"sent", response.Msg.GetSentCount(), "refused", response.Msg.GetRefusedCount())
	case isStale(err):
		s.metrics.ran(ctx, "stale")
		s.metrics.rejectedStale(ctx, "execute")
		s.log.WarnContext(ctx, "run dropped: the lease epoch is stale", "schedule_id", claim.GetScheduleId(), "epoch", claim.GetLeaseEpoch())
	default:
		s.metrics.ran(ctx, "error")
		s.log.WarnContext(ctx, "run failed; it is retried when the lease ends", "schedule_id", claim.GetScheduleId(),
			"epoch", claim.GetLeaseEpoch(), "reason", reasonOf(err))
	}
}

// keepLeaseAlive renews the lease until ctx ends. A stale answer means
// another scheduler owns the schedule now (or it was paused or canceled):
// the run is aborted.
func (s *Scheduler) keepLeaseAlive(ctx context.Context, abort context.CancelFunc, claim *corev1.ScheduleClaim) {
	ticker := time.NewTicker(s.cfg.RenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		callCtx, cancel := context.WithTimeout(ctx, s.cfg.CallTimeout)
		_, err := s.core.RenewScheduleLease(callCtx, connect.NewRequest(&corev1.RenewScheduleLeaseRequest{
			OrgId: claim.GetOrgId(), ScheduleId: claim.GetScheduleId(), LeaseEpoch: claim.GetLeaseEpoch(),
		}))
		cancel()
		switch {
		case err == nil, ctx.Err() != nil:
		case isStale(err):
			s.metrics.rejectedStale(ctx, "renew")
			s.log.WarnContext(ctx, "lease lost; aborting the run", "schedule_id", claim.GetScheduleId(), "epoch", claim.GetLeaseEpoch())
			abort()
			return
		default:
			s.log.WarnContext(ctx, "lease renewal failed", "schedule_id", claim.GetScheduleId(), "reason", reasonOf(err))
		}
	}
}

func isStale(err error) bool {
	code, _, ok := reason.FromError(err)
	return ok && code == reason.LeaseStale
}

func outcomeName(outcome corev1.ScheduleRunOutcome) string {
	switch outcome {
	case corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_SENT:
		return "sent"
	case corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_PARTIAL:
		return "partial"
	case corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_FAILED:
		return "failed"
	case corev1.ScheduleRunOutcome_SCHEDULE_RUN_OUTCOME_ABANDONED:
		return "abandoned"
	default:
		return "unknown"
	}
}
