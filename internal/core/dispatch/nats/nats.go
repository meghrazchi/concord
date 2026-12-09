// Package nats is the "nats" ports.Dispatcher driver
// (CONCORD_DISPATCH_DRIVER=nats, ADR-004): Dispatch publishes a queue entry
// ({org, message id, stream}) to CONCORD_TX or CONCORD_MKT with the message
// ID as Nats-Msg-Id, so a replay inside the duplicate window is dropped by
// the server. Dispatch returns nil only once the stream acknowledged the
// entry (it is durable on the stream's replicas); any failure is
// model.ErrUnavailable, so the outbox relay keeps the entry and retries
// (the outbox fallback of ADR-010).
//
// concord-worker consumes the entries and calls DeliveryService
// .DeliverMessage, so DKIM keys and policy never leave the core.
package nats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/mailq"
)

// Name is the driver name.
const Name = "nats"

// Defaults of Config.
const (
	DefaultPublishTimeout = 5 * time.Second
	provisionRetryMin     = time.Second
	provisionRetryMax     = 30 * time.Second
)

// Config configures the driver.
type Config struct {
	// Streams shapes the provisioned streams.
	Streams mailq.StreamConfig
	// PublishTimeout bounds one publish including its acknowledgement;
	// <= 0 means DefaultPublishTimeout.
	PublishTimeout time.Duration
}

// Dispatcher is the nats ports.Dispatcher. Its owner runs Run once (stream
// provisioning) and calls Close at shutdown.
type Dispatcher struct {
	nc          *natsgo.Conn
	js          jetstream.JetStream
	cfg         Config
	log         *slog.Logger
	provisioned atomic.Bool
}

var _ ports.Dispatcher = (*Dispatcher)(nil)

// New returns a dispatcher over nc. It does no I/O.
func New(conn *natsgo.Conn, cfg Config, log *slog.Logger) (*Dispatcher, error) {
	if conn == nil || log == nil {
		return nil, errors.New("dispatch/nats: a connection and a logger are required")
	}
	if err := cfg.Streams.Validate(); err != nil {
		return nil, fmt.Errorf("dispatch/nats: streams: %w", err)
	}
	if cfg.PublishTimeout <= 0 {
		cfg.PublishTimeout = DefaultPublishTimeout
	}
	js, err := jetstream.New(conn)
	if err != nil {
		return nil, fmt.Errorf("dispatch/nats: jetstream: %w", err)
	}
	return &Dispatcher{nc: conn, js: js, cfg: cfg, log: log}, nil
}

// Dispatch implements ports.Dispatcher. Errors: model.ErrInvalid when the
// stream or an identifier cannot form a subject (never retried);
// model.ErrUnavailable when the entry was not acknowledged.
func (d *Dispatcher) Dispatch(ctx context.Context, orgID model.OrgID, id model.MessageID, stream model.Stream) error {
	lane := mailq.Lane(stream)
	env := mailq.Envelope{OrgID: string(orgID), MessageID: string(id), Lane: lane}
	body, err := env.Marshal()
	if err != nil {
		return fmt.Errorf("dispatch/nats: %w: %w", model.ErrInvalid, err)
	}
	subject, err := mailq.Subject(lane, string(orgID))
	if err != nil {
		return fmt.Errorf("dispatch/nats: %w: %w", model.ErrInvalid, err)
	}
	msg := natsgo.NewMsg(subject)
	msg.Data = body
	mailq.InjectTrace(ctx, msg.Header)
	pctx, cancel := context.WithTimeout(ctx, d.cfg.PublishTimeout)
	defer cancel()
	if _, err := d.js.PublishMsg(pctx, msg, jetstream.WithMsgID(string(id)), jetstream.WithExpectStream(lane.Stream())); err != nil {
		return fmt.Errorf("dispatch/nats: publish: %w: %w", model.ErrUnavailable, err)
	}
	return nil
}

// Provision creates or verifies the streams once.
func (d *Dispatcher) Provision(ctx context.Context) error {
	if err := mailq.Provision(ctx, d.js, d.cfg.Streams); err != nil {
		return fmt.Errorf("dispatch/nats: %w", err)
	}
	d.provisioned.Store(true)
	return nil
}

// Provisioned reports whether the streams were provisioned.
func (d *Dispatcher) Provisioned() bool { return d.provisioned.Load() }

// Run provisions the streams, retrying with a doubling wait until it
// succeeds or ctx ends (NATS may start after the core). It returns
// mailq.ErrStreamMismatch without retrying: that needs an operator.
func (d *Dispatcher) Run(ctx context.Context) error {
	wait := provisionRetryMin
	for ctx.Err() == nil {
		err := d.Provision(ctx)
		if err == nil {
			d.log.InfoContext(ctx, "nats streams provisioned")
			return nil
		}
		if errors.Is(err, mailq.ErrStreamMismatch) {
			return err
		}
		if ctx.Err() == nil {
			d.log.WarnContext(ctx, "nats stream provisioning failed; retrying", "error", err, "retry_in", wait)
		}
		sleep(ctx, wait)
		wait = min(wait*2, provisionRetryMax)
	}
	return nil
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// Ready returns an error unless the connection is up.
func (d *Dispatcher) Ready(context.Context) error {
	if err := mailq.Ready(d.nc); err != nil {
		return fmt.Errorf("dispatch/nats: %w", err)
	}
	return nil
}

// Close drains the connection.
func (d *Dispatcher) Close(ctx context.Context) error {
	if err := mailq.Drain(ctx, d.nc); err != nil {
		return fmt.Errorf("dispatch/nats: %w", err)
	}
	return nil
}
