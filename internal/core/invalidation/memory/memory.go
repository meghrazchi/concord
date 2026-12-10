// Package memory is the in-process ports.CredentialInvalidationBus
// (CONCORD_INVALIDATION_DRIVER=memory) for development and tests: every
// subscriber of one Bus gets every message, synchronously. Two services
// subscribed to one Bus behave like two replicas.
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

// Bus is the in-process bus. The zero value is not usable: call New.
type Bus struct {
	mu        sync.Mutex
	next      int
	listeners map[int]*listener
	down      bool
}

type listener struct {
	handle   func(model.CredentialInvalidation)
	onHealth func(bool)
}

var _ ports.CredentialInvalidationBus = (*Bus)(nil)

// New returns an empty bus.
func New() *Bus { return &Bus{listeners: make(map[int]*listener)} }

// Publish implements ports.CredentialInvalidationBus. While the bus is down
// (SetDown) nothing is delivered and the error is model.ErrUnavailable.
func (b *Bus) Publish(_ context.Context, inv model.CredentialInvalidation) error {
	if err := inv.Validate(); err != nil {
		return fmt.Errorf("invalidation/memory: %w", err)
	}
	b.mu.Lock()
	if b.down {
		b.mu.Unlock()
		return fmt.Errorf("invalidation/memory: bus is down: %w", model.ErrUnavailable)
	}
	targets := b.snapshotLocked()
	b.mu.Unlock()
	for _, l := range targets {
		l.handle(inv)
	}
	return nil
}

// Subscribe implements ports.CredentialInvalidationBus.
func (b *Bus) Subscribe(_ context.Context, handle func(model.CredentialInvalidation), onHealth func(bool)) (io.Closer, error) {
	b.mu.Lock()
	if b.down {
		b.mu.Unlock()
		return nil, fmt.Errorf("invalidation/memory: bus is down: %w", model.ErrUnavailable)
	}
	id := b.next
	b.next++
	b.listeners[id] = &listener{handle: handle, onHealth: onHealth}
	b.mu.Unlock()
	onHealth(true)
	return closer(func() error {
		b.mu.Lock()
		delete(b.listeners, id)
		b.mu.Unlock()
		return nil
	}), nil
}

// SetDown simulates an outage for tests: subscribers are told they are
// unhealthy and publishes fail until SetDown(false), which reports them
// healthy again.
func (b *Bus) SetDown(down bool) {
	b.mu.Lock()
	b.down = down
	targets := b.snapshotLocked()
	b.mu.Unlock()
	for _, l := range targets {
		l.onHealth(!down)
	}
}

func (b *Bus) snapshotLocked() []*listener {
	targets := make([]*listener, 0, len(b.listeners))
	for _, l := range b.listeners {
		targets = append(targets, l)
	}
	return targets
}

type closer func() error

func (c closer) Close() error { return c() }
