package worker

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// idleRounds is how many empty fetches drop an organization from the
// active set (its consumer stays on the server until InactiveThreshold).
const idleRounds = 3

// orgState is one active organization's scheduling state.
type orgState struct {
	inflight int
	idle     int
	hold     time.Time // skipped until then (at its ack-pending cap)
	fetching bool      // a pull is in progress
}

// lane schedules one stream with fair share: every organization has its
// own durable pull consumer filtered on its subject, the lane round-robins
// over the active organizations, and each organization holds at most
// OrgInFlight of the lane's Concurrency slots. A noisy organization
// therefore never holds more than its share while others wait.
type lane struct {
	l       mailq.Lane
	js      jetstream.JetStream
	h       *handler
	cfg     Config
	log     *slog.Logger
	slots   int
	discov  time.Duration
	yield   func() bool // pauses fetching (marketing yields to a busy transactional lane)
	inflGau metric.Int64UpDownCounter

	kick chan struct{}

	mu        sync.Mutex
	orgs      map[string]*orgState
	cons      map[string]jetstream.Consumer // consumer handles; kept when an organization goes idle
	order     []string                      // round-robin order
	next      int                           // round-robin start
	busy      int                           // slots in use
	saturated bool                          // every slot was busy at the last round with work waiting

	wg sync.WaitGroup // in-flight handlers
}

func newLane(l mailq.Lane, js jetstream.JetStream, h *handler, cfg Config, log *slog.Logger, slots int, discover time.Duration, gauge metric.Int64UpDownCounter) *lane {
	return &lane{
		l: l, js: js, h: h, cfg: cfg, log: log.With("stream", string(l)), slots: slots, discov: discover,
		yield: func() bool { return false }, inflGau: gauge,
		kick: make(chan struct{}, 1), orgs: map[string]*orgState{}, cons: map[string]jetstream.Consumer{},
	}
}

// Saturated reports whether the lane had work waiting with every slot busy.
func (ln *lane) Saturated() bool {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	return ln.saturated
}

// wake asks the scheduler to run a round now. It never blocks.
func (ln *lane) wake() {
	select {
	case ln.kick <- struct{}{}:
	default:
	}
}

// touch marks org active (a doorbell from a publish) and wakes the lane.
func (ln *lane) touch(org string) {
	if !mailq.ValidToken(org) {
		return
	}
	ln.mu.Lock()
	if st, ok := ln.orgs[org]; ok {
		st.idle = 0
	} else {
		ln.orgs[org] = &orgState{}
		ln.order = append(ln.order, org)
	}
	ln.mu.Unlock()
	ln.wake()
}

// run schedules until runCtx ends. Handlers run with callCtx, which
// outlives runCtx so in-flight deliveries can finish during shutdown.
func (ln *lane) run(runCtx, callCtx context.Context) {
	discover := time.NewTicker(ln.discov)
	defer discover.Stop()
	ln.discover(runCtx)
	for runCtx.Err() == nil {
		if ln.round(runCtx, callCtx) {
			continue
		}
		select {
		case <-runCtx.Done():
		case <-ln.kick:
		case <-discover.C:
			ln.discover(runCtx)
		}
	}
}

// discover adds every organization with entries waiting in the stream.
func (ln *lane) discover(ctx context.Context) {
	s, err := ln.js.Stream(ctx, ln.l.Stream())
	if err != nil {
		if ctx.Err() == nil {
			ln.log.WarnContext(ctx, "queue stream lookup failed", "error", err)
		}
		return
	}
	info, err := s.Info(ctx, jetstream.WithSubjectFilter(ln.l.Wildcard()))
	if err != nil {
		if ctx.Err() == nil {
			ln.log.WarnContext(ctx, "queue stream info failed", "error", err)
		}
		return
	}
	for _, subject := range slices.Sorted(maps.Keys(info.State.Subjects)) {
		if org, ok := mailq.OrgFromSubject(ln.l, subject); ok {
			ln.touch(org)
		}
	}
}

// round makes one fair pass over the active organizations and reports
// whether it started any work.
func (ln *lane) round(runCtx, callCtx context.Context) bool {
	if ln.yield() {
		return false
	}
	orgs := ln.snapshot()
	started := false
	for i, org := range orgs {
		free := ln.free()
		if free == 0 {
			ln.setSaturated(true)
			return started
		}
		// Share the free slots evenly among the organizations left in
		// this pass, never exceeding the organization's own cap.
		share := max(1, free/(len(orgs)-i))
		started = ln.fetch(runCtx, callCtx, org, share) || started
	}
	ln.setSaturated(false)
	return started
}

// snapshot returns the active organizations in round-robin order and
// advances the start for the next pass.
func (ln *lane) snapshot() []string {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	if len(ln.order) == 0 {
		return nil
	}
	ln.next %= len(ln.order)
	out := make([]string, 0, len(ln.order))
	out = append(out, ln.order[ln.next:]...)
	out = append(out, ln.order[:ln.next]...)
	ln.next++
	return out
}

func (ln *lane) free() int {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	return ln.slots - ln.busy
}

func (ln *lane) setSaturated(v bool) {
	ln.mu.Lock()
	ln.saturated = v
	ln.mu.Unlock()
}

// fetch reserves up to share slots for org and pulls its entries in the
// background, so a slow pull or consumer setup never holds up the other
// organizations of the round. It reports whether it started a pull.
func (ln *lane) fetch(runCtx, callCtx context.Context, org string, share int) bool {
	cons, want := ln.reserve(org, share)
	if want == 0 {
		return false
	}
	ln.wg.Go(func() { ln.pull(runCtx, callCtx, org, cons, want) })
	return true
}

// pull fetches up to want entries of org without waiting and starts a
// handler for each. It creates the organization's consumer on first use.
func (ln *lane) pull(runCtx, callCtx context.Context, org string, cons jetstream.Consumer, want int) {
	start, got, failed := time.Now(), 0, false
	defer func() { ln.endPull(runCtx, org, want, got, failed, time.Since(start)) }()
	if cons == nil {
		consumer, err := ln.consumer(runCtx, org)
		if err != nil {
			failed = true
			if runCtx.Err() == nil {
				ln.log.WarnContext(runCtx, "queue consumer setup failed", "error", err)
			}
			return
		}
		ln.mu.Lock()
		ln.cons[org] = consumer
		ln.mu.Unlock()
		cons = consumer
	}
	batch, err := cons.FetchNoWait(want)
	if err != nil {
		failed = true
		ln.fetchFailed(runCtx, org, err)
		return
	}
	attrs := metric.WithAttributes(attribute.String("stream", string(ln.l)))
	for msg := range batch.Messages() {
		got++
		ln.inflGau.Add(context.WithoutCancel(runCtx), 1, attrs)
		ln.wg.Go(func() {
			defer ln.done(callCtx, org)
			if runCtx.Err() != nil {
				// Shutting down: hand the entry to another worker now.
				ln.h.nak(context.WithoutCancel(callCtx), msg, 0)
				return
			}
			ln.h.handle(callCtx, msg)
		})
	}
	if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
		failed = true
		ln.fetchFailed(runCtx, org, err)
	}
}

// slowEmptyPull is how long an empty pull may take before the organization
// is held off: the server holds a no-wait pull open while the organization
// is at its ack-pending cap (entries waiting for a delayed redelivery).
const slowEmptyPull = 250 * time.Millisecond

// endPull releases the unused reservation of a pull, updates the
// organization's idle count and hold-off, and wakes the scheduler.
func (ln *lane) endPull(ctx context.Context, org string, want, got int, failed bool, took time.Duration) {
	ln.release(org, want-got)
	ln.mu.Lock()
	if state, ok := ln.orgs[org]; ok {
		state.fetching = false
		switch {
		case got > 0:
			state.idle = 0
		case !failed && took >= slowEmptyPull:
			// At its ack-pending cap: skip it for a while, but keep it
			// active (its entries come back after their delay).
			state.hold = time.Now().Add(ln.holdOff())
		default:
			state.idle++
			if state.idle >= idleRounds && state.inflight == 0 {
				ln.drop(org)
			}
		}
	}
	ln.mu.Unlock()
	if got > 0 || failed {
		ln.log.DebugContext(ctx, "queue pull finished", "entries", got, "failed", failed)
	}
	ln.wake()
}

// fetchFailed logs a failed pull. Only an error that says the consumer is
// gone forgets the organization's consumer handle, so the next pull
// creates it again; anything else keeps it, because creating a consumer is
// a JetStream API (and, replicated, raft) write. An organization at its
// ack-pending cap is normal: it is held off and logged at debug level.
func (ln *lane) fetchFailed(ctx context.Context, org string, err error) {
	capped := ackPendingCapped(err)
	ln.mu.Lock()
	switch {
	case consumerGone(err):
		delete(ln.cons, org)
	case capped:
		if st, ok := ln.orgs[org]; ok {
			st.hold = time.Now().Add(ln.holdOff())
		}
	}
	ln.mu.Unlock()
	switch {
	case ctx.Err() != nil:
	case capped:
		ln.log.DebugContext(ctx, "organization at its ack-pending cap")
	default:
		ln.log.WarnContext(ctx, "queue fetch failed", "error", err)
	}
}

// holdOff is how long an organization at its ack-pending cap is skipped:
// its entries come back no sooner than the shortest redelivery delay.
func (ln *lane) holdOff() time.Duration { return min(ln.cfg.BackoffMin, maxHoldOff) }

// maxHoldOff caps holdOff.
const maxHoldOff = time.Second

// consumerGone reports whether a pull failed because the consumer no
// longer exists on the server (removed by its inactive threshold or by
// hand).
func consumerGone(err error) bool {
	return errors.Is(err, jetstream.ErrConsumerDeleted) || errors.Is(err, jetstream.ErrConsumerNotFound) ||
		errors.Is(err, jetstream.ErrConsumerDoesNotExist) || errors.Is(err, nats.ErrNoResponders)
}

// ackPendingCapped reports the server's "Exceeded MaxAckPending" pull
// status (older servers), which has no sentinel error.
func ackPendingCapped(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "maxackpending")
}

// reserve claims up to share slots for org (bounded by its cap) and marks
// a pull in progress; it returns the organization's consumer (nil until
// created) and the claimed slots. It does no I/O.
func (ln *lane) reserve(org string, share int) (jetstream.Consumer, int) {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	st, ok := ln.orgs[org]
	if !ok || st.fetching || time.Now().Before(st.hold) {
		return nil, 0
	}
	want := min(share, ln.cfg.OrgInFlight-st.inflight, ln.slots-ln.busy)
	if want <= 0 {
		return nil, 0
	}
	st.inflight += want
	ln.busy += want
	st.fetching = true
	return ln.cons[org], want
}

// release returns n reserved slots of org.
func (ln *lane) release(org string, n int) {
	if n <= 0 {
		return
	}
	ln.mu.Lock()
	if st, ok := ln.orgs[org]; ok {
		st.inflight -= n
	}
	ln.busy -= n
	ln.mu.Unlock()
}

// done releases the slot of one finished handler and wakes the scheduler.
func (ln *lane) done(ctx context.Context, org string) {
	ln.release(org, 1)
	ln.inflGau.Add(context.WithoutCancel(ctx), -1, metric.WithAttributes(attribute.String("stream", string(ln.l))))
	ln.wake()
}

// drop removes org from the active set; the caller holds mu.
func (ln *lane) drop(org string) {
	delete(ln.orgs, org)
	if i := slices.Index(ln.order, org); i >= 0 {
		ln.order = slices.Delete(ln.order, i, i+1)
	}
}

// consumerName is the durable consumer of org on the lane, shared by every
// worker replica.
func (ln *lane) consumerName(org string) string { return "worker_" + ln.l.Short() + "_" + org }

// consumerSetupTimeout bounds creating a consumer. It runs inside a round,
// so it is kept short: a slow JetStream API delays the other organizations.
const consumerSetupTimeout = 3 * time.Second

// consumer creates or updates the durable consumer of org.
func (ln *lane) consumer(ctx context.Context, org string) (jetstream.Consumer, error) {
	cctx, cancel := context.WithTimeout(ctx, consumerSetupTimeout)
	defer cancel()
	cons, err := ln.js.CreateOrUpdateConsumer(cctx, ln.l.Stream(), jetstream.ConsumerConfig{
		Durable:       ln.consumerName(org),
		Description:   "concord-worker fair-share consumer",
		FilterSubject: mailq.OrgFilter(ln.l, org),
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       ln.cfg.AckWait(),
		// Unlimited: the handler decides the give-up from NumDelivered
		// (Config.lastAttempt), so an interrupted final attempt is
		// redelivered instead of stranded by the server's limit.
		MaxDeliver:        -1,
		MaxAckPending:     ln.cfg.OrgMaxAckPending,
		DeliverPolicy:     jetstream.DeliverAllPolicy,
		InactiveThreshold: ln.cfg.ConsumerInactiveThreshold,
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // logged by the caller with the lane
	}
	return cons, nil
}
