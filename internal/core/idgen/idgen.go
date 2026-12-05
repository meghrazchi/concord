// Package idgen implements ports.IDGenerator with UUIDv7 values built from
// the injected clock and crypto/rand.
package idgen

import (
	"crypto/rand"
	"io"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Generator creates UUIDv7 identifiers. It is safe for concurrent use.
type Generator struct {
	clock ports.Clock
	rand  io.Reader
}

var _ ports.IDGenerator = (*Generator)(nil)

// New returns a generator reading time from clk and randomness from
// crypto/rand.
func New(clk ports.Clock) *Generator { return &Generator{clock: clk, rand: rand.Reader} }

// NewWithReader returns a generator using r for randomness (tests only).
func NewWithReader(clk ports.Clock, r io.Reader) *Generator { return &Generator{clock: clk, rand: r} }

// NewUUID returns a new UUIDv7.
func (g *Generator) NewUUID() (model.UUID, error) {
	u, err := model.NewUUIDv7(g.clock.Now(), g.rand)
	if err != nil {
		return model.NilUUID, err //nolint:wrapcheck // model already adds context
	}
	return u, nil
}
