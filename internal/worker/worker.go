// Package worker is concord-worker's queue consumer (ADR-004, ADR-013): it
// pulls delivery entries from the CONCORD_TX and CONCORD_MKT JetStream
// streams and asks the Mail Core to deliver each one through
// DeliveryService.DeliverMessage. The worker holds no tenant state, no DKIM
// keys and no database credentials; every outbound message still passes
// the core's policy at intake and is signed by the core.
//
// Scheduling (fair share):
//
//   - Each organization has its own durable pull consumer per lane, filtered
//     on its subject; the lane round-robins over organizations with waiting
//     entries and lets each hold at most CONCORD_WORKER_ORG_INFLIGHT slots,
//     so one organization's backlog never starves another.
//   - Transactional and marketing lanes have separate slot pools, and the
//     marketing lane stops fetching while every transactional slot is busy
//     with work waiting, so transactional mail is always served first.
//
// Outcomes: success acknowledges the entry; deferred recipients or a core
// failure redeliver it after a doubling delay. From attempt
// CONCORD_WORKER_MAX_DELIVER on, attempts are final and the core bounces
// what is still pending; a final attempt that ends without an outcome from
// the core is retried (CONCORD_WORKER_FINAL_RETRIES more times) instead of
// dropped. The worker, not the server's max deliveries, decides the give-up,
// so an interrupted attempt is always redelivered. Malformed entries,
// entries the core rejects and entries past the last attempt are copied to
// CONCORD_DLQ and terminated; "concord-worker dlq-replay" puts them back.
// Shutdown stops fetching, lets in-flight deliveries finish within the
// budget and redelivers the rest at once.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// DeliveryClient is the part of the generated DeliveryService client the
// worker uses (a fake in tests).
type DeliveryClient interface {
	// DeliverMessage runs one delivery attempt in the core.
	DeliverMessage(ctx context.Context, req *connect.Request[corev1.DeliverMessageRequest]) (*connect.Response[corev1.DeliverMessageResponse], error)
}

// Options are the worker's dependencies.
type Options struct {
	// Conn is the NATS connection; the worker drains it at shutdown.
	Conn *nats.Conn
	// Core delivers messages.
	Core DeliveryClient
	// Config tunes the lanes.
	Config Config
	// Logger receives operational logs.
	Logger *slog.Logger
	// Meter and Tracer are optional (nil records nothing).
	Meter metric.Meter
	// Tracer creates one consumer span per delivery attempt.
	Tracer trace.Tracer
}

// Worker consumes the delivery lanes.
type Worker struct {
	nc    *nats.Conn
	lanes []*lane
	log   *slog.Logger
	sub   *nats.Subscription

	mu         sync.Mutex
	runCancel  context.CancelFunc
	callCancel context.CancelFunc
	running    sync.WaitGroup
}

// New validates opts and builds the lanes. It does no I/O.
func New(opts Options) (*Worker, error) {
	if opts.Conn == nil || opts.Core == nil || opts.Logger == nil {
		return nil, errors.New("worker: a NATS connection, a core client and a logger are required")
	}
	if err := opts.Config.validateLimits(); len(err) > 0 {
		return nil, fmt.Errorf("worker: %w", errors.Join(err...))
	}
	meter := opts.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("worker")
	}
	tracer := opts.Tracer
	if tracer == nil {
		tracer = tracenoop.NewTracerProvider().Tracer("worker")
	}
	jetStream, err := jetstream.New(opts.Conn)
	if err != nil {
		return nil, fmt.Errorf("worker: jetstream: %w", err)
	}
	instruments, err := newMetrics(meter)
	if err != nil {
		return nil, err
	}
	cfg := opts.Config
	worker := &Worker{nc: opts.Conn, log: opts.Logger}
	var tx *lane
	for _, l := range cfg.lanes() {
		h := &handler{lane: l, core: opts.Core, js: jetStream, cfg: cfg, log: opts.Logger, tracer: tracer, outcomes: instruments.outcomes, duration: instruments.duration}
		slots, every := cfg.TxConcurrency, cfg.TxDiscoverInterval
		if l == mailq.LaneMkt {
			slots, every = cfg.MktConcurrency, cfg.MktDiscoverInterval
		}
		ln := newLane(l, jetStream, h, cfg, opts.Logger, slots, every, instruments.inflight)
		if l == mailq.LaneTx {
			tx = ln
		} else if tx != nil {
			ln.yield = tx.Saturated
		}
		worker.lanes = append(worker.lanes, ln)
	}
	if len(worker.lanes) == 0 {
		return nil, errors.New("worker: no lane selected")
	}
	return worker, nil
}

// metrics are the worker's instruments.
type metrics struct {
	outcomes metric.Int64Counter
	duration metric.Float64Histogram
	inflight metric.Int64UpDownCounter
}

func newMetrics(meter metric.Meter) (metrics, error) {
	var instruments metrics
	var errs [3]error
	instruments.outcomes, errs[0] = meter.Int64Counter("concord_worker_deliveries_total",
		metric.WithDescription("Queue entries processed, by stream and outcome."))
	instruments.duration, errs[1] = meter.Float64Histogram("concord_worker_delivery_duration_seconds",
		metric.WithDescription("Time to process one queue entry, by stream."), metric.WithUnit("s"))
	instruments.inflight, errs[2] = meter.Int64UpDownCounter("concord_worker_inflight",
		metric.WithDescription("Deliveries in flight, by stream."))
	if err := errors.Join(errs[:]...); err != nil {
		return metrics{}, fmt.Errorf("worker: metrics: %w", err)
	}
	return instruments, nil
}

// doorbellFlushTimeout bounds the wait for the server to confirm the
// doorbell subscription in Start.
const doorbellFlushTimeout = 5 * time.Second

// Start subscribes the transactional doorbell and starts the lanes. It
// returns at once; Shutdown stops them.
func (w *Worker) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.runCancel != nil {
		return errors.New("worker: already started")
	}
	for _, ln := range w.lanes {
		if ln.l != mailq.LaneTx {
			continue
		}
		// Every publish to CONCORD_TX also reaches plain subscribers of
		// its subject: use it to wake the lane without waiting for the
		// next scan. Only the subject is read.
		sub, err := w.nc.Subscribe(mailq.LaneTx.Wildcard(), func(m *nats.Msg) {
			if org, ok := mailq.OrgFromSubject(mailq.LaneTx, m.Subject); ok {
				ln.touch(org)
			}
		})
		if err != nil {
			return fmt.Errorf("worker: doorbell: %w", err)
		}
		w.sub = sub
		// Subscribe returns before the server has the subscription. Wait
		// for it (a round trip) before the lanes start: an entry published
		// earlier is then found by the lane's first scan, a later one rings
		// the doorbell. Without this an entry published in between waited
		// for the next scan (TestCappedOrganizationDoesNotStallTheLane).
		flushCtx, cancelFlush := context.WithTimeout(ctx, doorbellFlushTimeout)
		err = w.nc.FlushWithContext(flushCtx)
		cancelFlush()
		if err != nil {
			return fmt.Errorf("worker: doorbell: %w", err)
		}
	}
	runCtx, runCancel := context.WithCancel(context.WithoutCancel(ctx))
	callCtx, callCancel := context.WithCancel(context.WithoutCancel(ctx))
	w.runCancel, w.callCancel = runCancel, callCancel
	for _, ln := range w.lanes {
		w.running.Go(func() { ln.run(runCtx, callCtx) })
	}
	w.log.InfoContext(ctx, "worker lanes started")
	return nil
}

// Ready returns an error unless NATS is connected.
func (w *Worker) Ready(context.Context) error {
	if err := mailq.Ready(w.nc); err != nil {
		return fmt.Errorf("worker: %w", err)
	}
	return nil
}

// Shutdown stops fetching, waits for in-flight deliveries until ctx ends
// (then cancels them; their entries are redelivered at once) and drains the
// NATS connection.
func (w *Worker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	runCancel, callCancel := w.runCancel, w.callCancel
	w.mu.Unlock()
	if w.sub != nil {
		if err := w.sub.Unsubscribe(); err != nil && !errors.Is(err, nats.ErrConnectionClosed) {
			w.log.WarnContext(ctx, "doorbell unsubscribe failed", "error", err)
		}
	}
	if runCancel != nil {
		runCancel()
		w.running.Wait()
		finished := make(chan struct{})
		go func() {
			for _, ln := range w.lanes {
				ln.wg.Wait()
			}
			close(finished)
		}()
		select {
		case <-finished:
		case <-ctx.Done():
			w.log.WarnContext(ctx, "shutdown budget exhausted; interrupting in-flight deliveries")
			callCancel()
			<-finished
		}
		callCancel()
	}
	if err := mailq.Drain(ctx, w.nc); err != nil {
		return fmt.Errorf("worker: %w", err)
	}
	return nil
}
