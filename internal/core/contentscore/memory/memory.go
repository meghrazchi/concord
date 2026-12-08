// Package memory is a ports.ContentScorer with a settable verdict, for local
// development and tests (CONCORD_CONTENT_SCORER_DRIVER=memory). It scores
// every message 0 until told otherwise and must not be used in production.
package memory

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "memory"

// Scorer returns the configured verdict. It is safe for concurrent use.
type Scorer struct {
	mu       sync.Mutex
	score    ports.ContentScore
	err      error
	maxBytes int
	calls    int
}

var _ ports.ContentScorer = (*Scorer)(nil)

// New returns a scorer that scores every message 0 and accepts content up
// to maxBytes (<= 0: unlimited).
func New(maxBytes int) *Scorer { return &Scorer{maxBytes: maxBytes} }

// Set makes every later call return s (symbols are sorted and bounded).
func (m *Scorer) Set(s ports.ContentScore) {
	syms := slices.Clone(s.Symbols)
	slices.Sort(syms)
	if len(syms) > model.MaxContentSymbols {
		syms = syms[:model.MaxContentSymbols]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.score, m.err = ports.ContentScore{Score: s.Score, Symbols: syms}, nil
}

// Fail makes every later call return err (nil restores the verdict).
func (m *Scorer) Fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

// Calls returns the number of Score calls.
func (m *Scorer) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// Score implements ports.ContentScorer.
func (m *Scorer) Score(ctx context.Context, content []byte) (ports.ContentScore, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if err := ctx.Err(); err != nil {
		return ports.ContentScore{}, fmt.Errorf("memory scorer: %w: %w", model.ErrUnavailable, err)
	}
	if m.maxBytes > 0 && len(content) > m.maxBytes {
		return ports.ContentScore{}, model.Invalid("content", "larger than the scorer's limit")
	}
	if m.err != nil {
		return ports.ContentScore{}, m.err
	}
	return ports.ContentScore{Score: m.score.Score, Symbols: slices.Clone(m.score.Symbols)}, nil
}
