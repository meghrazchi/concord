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

	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// idleRounds is how many empty fetches drop an organization from the
// active set (its consumer stays on the server until InactiveThreshold).
const idleRounds = 3

// orgState is one organization's consumer and local in-flight count.
type orgState struct {
	cons     jetstream.Consumer
	inflight int
	idle     int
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
	order     []string // round-robin order
	next      int      // round-robin start
	busy      int      // slots in use
	saturated bool     // every slot was busy at the last round with work waiting

	wg sync.WaitGroup // in-flight handlers
}

func newLane(l mailq.Lane, js jetstream.JetStream, h *handler, cfg Config, log *slog.Logger, slots int, discover time.Duration, gauge metric.Int64UpDownCounter) *lane {
	return &lane{
		l: l, js: js, h: h, cfg: cfg, log: log.With("stream", string(l)), slots: slots, discov: discover,
		yield: func() bool { return false }, inflGau: gauge,
		kick: make(chan struct{}, 1), orgs: map[string]*orgState{},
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
		n := ln.fetch(runCtx, callCtx, org, share)
		started = started || n > 0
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

// fetch pulls up to share entries of org without waiting and starts a
// handler for each; it returns how many it started.
func (ln *lane) fetch(runCtx, callCtx context.Context, org string, share int) int {
	cons, want := ln.reserve(runCtx, org, share)
	if want == 0 {
		return 0
	}
	batch, err := cons.FetchNoWait(want)
	if err != nil {
		ln.release(org, want)
		ln.fetchFailed(runCtx, org, err)
		return 0
	}
	got := 0
	for msg := range batch.Messages() {
		got++
		ln.wg.Go(func() {
			defer ln.done(callCtx, org)
			ln.h.handle(callCtx, msg)
		})
	}
	if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
		ln.fetchFailed(runCtx, org, err)
	}
	ln.release(org, want-got)
	ln.mu.Lock()
	if st, ok := ln.orgs[org]; ok {
		if got == 0 {
			st.idle++
			if st.idle >= idleRounds && st.inflight == 0 {
				ln.drop(org)
			}
		} else {
			st.idle = 0
		}
	}
	ln.mu.Unlock()
	if got > 0 {
		ln.inflGau.Add(runCtx, int64(got), metric.WithAttributes(attribute.String("stream", string(ln.l))))
	}
	return got
}

// fetchFailed logs a failed pull and forgets the organization's consumer
// handle, so the next round creates it again (it may have been removed by
// the server). An organization at its ack-pending cap (entries waiting for
// a delayed redelivery) is normal and logged at debug level.
func (ln *lane) fetchFailed(ctx context.Context, org string, err error) {
	ln.mu.Lock()
	if st, ok := ln.orgs[org]; ok {
		st.cons = nil
	}
	ln.mu.Unlock()
	switch {
	case ctx.Err() != nil:
	case strings.Contains(strings.ToLower(err.Error()), "maxackpending"):
		ln.log.DebugContext(ctx, "organization at its ack-pending cap")
	default:
		ln.log.WarnContext(ctx, "queue fetch failed", "error", err)
	}
}

// reserve claims up to share slots for org (bounded by its cap) and
// returns its consumer, creating it on first use.
func (ln *lane) reserve(ctx context.Context, org string, share int) (jetstream.Consumer, int) {
	ln.mu.Lock()
	st, ok := ln.orgs[org]
	if !ok {
		ln.mu.Unlock()
		return nil, 0
	}
	want := min(share, ln.cfg.OrgInFlight-st.inflight, ln.slots-ln.busy)
	if want <= 0 {
		ln.mu.Unlock()
		return nil, 0
	}
	st.inflight += want
	ln.busy += want
	cons := st.cons
	ln.mu.Unlock()
	if cons != nil {
		return cons, want
	}
	cons, err := ln.consumer(ctx, org)
	if err != nil {
		ln.release(org, want)
		if ctx.Err() == nil {
			ln.log.WarnContext(ctx, "queue consumer setup failed", "error", err)
		}
		return nil, 0
	}
	ln.mu.Lock()
	if st, ok := ln.orgs[org]; ok {
		st.cons = cons
	}
	ln.mu.Unlock()
	return cons, want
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

// consumer creates or updates the durable consumer of org.
func (ln *lane) consumer(ctx context.Context, org string) (jetstream.Consumer, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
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
