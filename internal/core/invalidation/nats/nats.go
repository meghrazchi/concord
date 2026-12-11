// Package nats is the NATS ports.CredentialInvalidationBus and
// ports.OAuthInvalidationBus (CONCORD_INVALIDATION_DRIVER=nats):
// invalidations travel as JSON on the core NATS subjects Subject and
// OAuthSubject, which carry opaque IDs only. It uses core NATS
// (no JetStream): a message is delivered to the replicas connected at that
// moment, and anything missed is covered by the cache TTL and by the
// subscriber dropping its cache when the subscription comes back (Subscribe
// reports every gap through onHealth).
package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "nats"

// Subject is the core NATS subject of credential cache invalidations.
const Subject = "core.credential.invalidate"

// OAuthSubject is the core NATS subject of OAuth access token invalidations.
// It is separate from Subject so that replicas of a release that predates it,
// which do not subscribe to it, never receive a message they cannot read.
const OAuthSubject = "core.oauth.invalidate"

// Defaults of Config.
const (
	DefaultFlushTimeout = 5 * time.Second
	DefaultPollInterval = time.Second
)

// Config tunes the driver. Zero values take the defaults.
type Config struct {
	// FlushTimeout bounds the round trip that confirms a subscription (and
	// a publish) reached the server.
	FlushTimeout time.Duration
	// PollInterval is how often the subscription's health is checked.
	PollInterval time.Duration
}

func (c Config) withDefaults() Config {
	if c.FlushTimeout <= 0 {
		c.FlushTimeout = DefaultFlushTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	return c
}

// Bus is the NATS bus. The connection is owned by the caller.
type Bus struct {
	nc  *natsgo.Conn
	cfg Config
}

var _ ports.CredentialInvalidationBus = (*Bus)(nil)

// New returns a bus over conn. It does no I/O.
func New(conn *natsgo.Conn, cfg Config) (*Bus, error) {
	if conn == nil {
		return nil, errors.New("invalidation/nats: a connection is required")
	}
	return &Bus{nc: conn, cfg: cfg.withDefaults()}, nil
}

// codec is how one kind of invalidation travels: its subject, its checks
// and its JSON body (opaque identifiers only).
type codec[M any] struct {
	subject  string
	validate func(M) error
	encode   func(M) any
	// decode turns a body into a message; a body it cannot read yields the
	// zero message, which fails validate, so the handler counts and logs it.
	decode func([]byte) M
}

// credentialWire is the body of a credential invalidation.
type credentialWire struct {
	OrgID        string `json:"org_id"`
	CredentialID string `json:"credential_id,omitempty"`
}

var credentialCodec = codec[model.CredentialInvalidation]{
	subject:  Subject,
	validate: model.CredentialInvalidation.Validate,
	encode: func(inv model.CredentialInvalidation) any {
		return credentialWire{OrgID: string(inv.OrgID), CredentialID: string(inv.CredentialID)}
	},
	decode: func(data []byte) model.CredentialInvalidation {
		var body credentialWire
		if json.Unmarshal(data, &body) != nil {
			return model.CredentialInvalidation{}
		}
		return model.CredentialInvalidation{OrgID: model.OrgID(body.OrgID), CredentialID: model.CredentialID(body.CredentialID)}
	},
}

// Publish implements ports.CredentialInvalidationBus. It returns once the
// server has the message; any failure is model.ErrUnavailable.
func (b *Bus) Publish(ctx context.Context, inv model.CredentialInvalidation) error {
	return publish(ctx, b, credentialCodec, inv)
}

func publish[M any](ctx context.Context, bus *Bus, c codec[M], msg M) error {
	if err := c.validate(msg); err != nil {
		return fmt.Errorf("invalidation/nats: %w", err)
	}
	body, err := json.Marshal(c.encode(msg))
	if err != nil {
		return fmt.Errorf("invalidation/nats: encode: %w", err)
	}
	if err := bus.nc.Publish(c.subject, body); err != nil {
		return fmt.Errorf("invalidation/nats: publish: %w", model.ErrUnavailable)
	}
	if err := bus.nc.FlushTimeout(flushBudget(ctx, bus.cfg.FlushTimeout)); err != nil {
		return fmt.Errorf("invalidation/nats: flush: %w", model.ErrUnavailable)
	}
	return nil
}

// flushBudget is the smaller of the configured timeout and the time left
// on ctx.
func flushBudget(ctx context.Context, limit time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		return min(limit, max(time.Until(deadline), time.Millisecond))
	}
	return limit
}

// Subscribe implements ports.CredentialInvalidationBus. It returns after the
// server confirmed the subscription. A background check reports every
// disconnect, reconnect and dropped message through onHealth (false, then
// true once the subscription is live again).
func (b *Bus) Subscribe(ctx context.Context, handle func(model.CredentialInvalidation), onHealth func(bool)) (io.Closer, error) {
	return subscribe(ctx, b, credentialCodec, handle, onHealth)
}

func subscribe[M any](ctx context.Context, bus *Bus, c codec[M], handle func(M), onHealth func(bool)) (io.Closer, error) {
	sub, err := bus.nc.Subscribe(c.subject, func(msg *natsgo.Msg) { handle(c.decode(msg.Data)) })
	if err != nil {
		return nil, fmt.Errorf("invalidation/nats: subscribe: %w", model.ErrUnavailable)
	}
	if err := bus.nc.FlushTimeout(flushBudget(ctx, bus.cfg.FlushTimeout)); err != nil {
		return nil, errors.Join(fmt.Errorf("invalidation/nats: confirming the subscription: %w", model.ErrUnavailable), sub.Unsubscribe())
	}
	w := &watcher{bus: bus, sub: sub, onHealth: onHealth, stop: make(chan struct{}), healthy: true}
	w.reconnects = bus.nc.Stats().Reconnects
	onHealth(true)
	w.wg.Go(w.run)
	return w, nil
}

// watcher polls the connection and subscription, and reports transitions.
type watcher struct {
	bus      *Bus
	sub      *natsgo.Subscription
	onHealth func(bool)
	stop     chan struct{}
	wg       sync.WaitGroup
	once     sync.Once

	reconnects uint64
	dropped    int
	healthy    bool
}

// Close implements io.Closer: it stops the check and unsubscribes.
func (w *watcher) Close() error {
	w.once.Do(func() { close(w.stop) })
	w.wg.Wait()
	if err := w.sub.Unsubscribe(); err != nil && !errors.Is(err, natsgo.ErrConnectionClosed) && !errors.Is(err, natsgo.ErrBadSubscription) {
		return fmt.Errorf("invalidation/nats: unsubscribe: %w", err)
	}
	return nil
}

func (w *watcher) run() {
	ticker := time.NewTicker(w.bus.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			w.check()
		}
	}
}

// check reports a gap when the connection is down, the subscription is no
// longer valid, the client reconnected since the last check (messages sent
// meanwhile were lost) or it dropped messages (slow consumer).
func (w *watcher) check() {
	up := w.bus.nc.IsConnected() && w.sub.IsValid()
	reconnects := w.bus.nc.Stats().Reconnects
	dropped, droppedErr := w.sub.Dropped()
	if droppedErr != nil {
		dropped = w.dropped // an invalid subscription is reported through up
	}
	gap := reconnects != w.reconnects || dropped != w.dropped
	w.reconnects, w.dropped = reconnects, dropped
	switch {
	case !up:
		if w.healthy {
			w.healthy = false
			w.onHealth(false)
		}
	case gap || !w.healthy:
		if w.healthy {
			w.onHealth(false) // a gap the poll interval hid: report it
		}
		w.healthy = true
		w.onHealth(true)
	}
}
