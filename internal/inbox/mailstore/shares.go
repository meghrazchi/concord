package mailstore

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Sharer applies the shares of an account to the mail server: which other
// accounts may open its mail, and with which rights. The management API of
// the server has no call for folder access, so it is a port of its own
// beside Store; the reconciler calls it before it records a principal's
// SharesDigest, so a failed apply is retried at the next pass.
//
// Concord owns the whole access list of a managed account: ApplyShares
// replaces it, so access granted on the server by hand is removed.
type Sharer interface {
	// ApplyShares makes shares the only access to owner's mail (the
	// account's address); an empty set removes all of it. Errors:
	// ErrNotFound when the server answers that owner or a grantee has no
	// mail account; ErrRejected; ErrUnavailable (also when the server
	// refuses the login, which it does for an account that does not exist
	// yet: the next pass retries).
	ApplyShares(ctx context.Context, owner string, shares []Share) error
}

// MemorySharer is an in-memory Sharer for tests and local development. It
// is safe for concurrent use.
type MemorySharer struct {
	mu      sync.Mutex
	applied map[string][]Share
	calls   int
	// Fail, when set, is consulted before every call with the owner; a
	// non-nil result fails the call.
	Fail func(owner string) error
}

var _ Sharer = (*MemorySharer)(nil)

// NewMemorySharer returns an empty sharer.
func NewMemorySharer() *MemorySharer { return &MemorySharer{applied: map[string][]Share{}} }

// ApplyShares implements Sharer.
func (m *MemorySharer) ApplyShares(ctx context.Context, owner string, shares []Share) error {
	if err := ctx.Err(); err != nil {
		return ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.Fail != nil {
		if err := m.Fail(owner); err != nil {
			return err
		}
	}
	if len(shares) == 0 {
		delete(m.applied, strings.ToLower(owner))
		return nil
	}
	m.applied[strings.ToLower(owner)] = normShares(slices.Clone(shares))
	return nil
}

// Applied returns what was last applied to owner's account (nil when none).
func (m *MemorySharer) Applied(owner string) []Share {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.applied[strings.ToLower(owner)])
}

// Owners returns the accounts that have shares applied.
func (m *MemorySharer) Owners() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.applied))
}

// Calls returns the number of ApplyShares calls.
func (m *MemorySharer) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}
