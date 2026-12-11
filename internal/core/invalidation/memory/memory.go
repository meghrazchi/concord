// Package memory is the in-process ports.CredentialInvalidationBus and
// ports.OAuthInvalidationBus (CONCORD_INVALIDATION_DRIVER=memory) for
// development and tests: every subscriber of one bus gets every message,
// synchronously. Two services subscribed to one Bus behave like two
// replicas.
package memory

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "memory"

// Bus is the in-process bus of credential invalidations; OAuth returns the
// bus of OAuth invalidations that goes down and up with it. The zero value is
// not usable: call New.
type Bus struct {
	channel[model.CredentialInvalidation]
	oauth *OAuthBus
}

// OAuthBus is the in-process bus of OAuth invalidations.
type OAuthBus struct {
	channel[model.OAuthInvalidation]
}

var (
	_ ports.CredentialInvalidationBus = (*Bus)(nil)
	_ ports.OAuthInvalidationBus      = (*OAuthBus)(nil)
)

// New returns an empty bus.
func New() *Bus {
	return &Bus{
		channel: newChannel(model.CredentialInvalidation.Validate),
		oauth:   &OAuthBus{channel: newChannel(model.OAuthInvalidation.Validate)},
	}
}

// OAuth returns the bus of OAuth invalidations.
func (b *Bus) OAuth() *OAuthBus { return b.oauth }

// SetDown simulates an outage of both buses for tests: subscribers are told
// they are unhealthy and publishes fail until SetDown(false), which reports
// them healthy again.
func (b *Bus) SetDown(down bool) {
	b.setDown(down)
	b.oauth.setDown(down)
}

// SetDown simulates an outage of this bus only; see Bus.SetDown.
func (b *OAuthBus) SetDown(down bool) { b.setDown(down) }

// channel delivers messages of one kind to its subscribers.
type channel[M any] struct {
	validate  func(M) error
	mu        sync.Mutex
	next      int
	listeners map[int]*listener[M]
	down      bool
}

type listener[M any] struct {
	handle   func(M)
	onHealth func(bool)
}

func newChannel[M any](validate func(M) error) channel[M] {
	return channel[M]{validate: validate, listeners: make(map[int]*listener[M])}
}

// Publish sends msg to every subscriber. While the bus is down nothing is
// delivered and the error is model.ErrUnavailable.
func (c *channel[M]) Publish(_ context.Context, msg M) error {
	if err := c.validate(msg); err != nil {
		return fmt.Errorf("invalidation/memory: %w", err)
	}
	c.mu.Lock()
	if c.down {
		c.mu.Unlock()
		return fmt.Errorf("invalidation/memory: bus is down: %w", model.ErrUnavailable)
	}
	targets := c.snapshotLocked()
	c.mu.Unlock()
	for _, l := range targets {
		l.handle(msg)
	}
	return nil
}

// Subscribe delivers every message to handle until the Closer is closed.
func (c *channel[M]) Subscribe(_ context.Context, handle func(M), onHealth func(bool)) (io.Closer, error) {
	c.mu.Lock()
	if c.down {
		c.mu.Unlock()
		return nil, fmt.Errorf("invalidation/memory: bus is down: %w", model.ErrUnavailable)
	}
	id := c.next
	c.next++
	c.listeners[id] = &listener[M]{handle: handle, onHealth: onHealth}
	c.mu.Unlock()
	onHealth(true)
	return closer(func() error {
		c.mu.Lock()
		delete(c.listeners, id)
		c.mu.Unlock()
		return nil
	}), nil
}

func (c *channel[M]) setDown(down bool) {
	c.mu.Lock()
	c.down = down
	targets := c.snapshotLocked()
	c.mu.Unlock()
	for _, l := range targets {
		l.onHealth(!down)
	}
}

func (c *channel[M]) snapshotLocked() []*listener[M] {
	targets := make([]*listener[M], 0, len(c.listeners))
	for _, l := range c.listeners {
		targets = append(targets, l)
	}
	return targets
}

type closer func() error

func (c closer) Close() error { return c() }
