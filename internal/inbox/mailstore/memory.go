package mailstore

import (
	"context"
	"slices"
	"strings"
	"sync"
)

// Memory is an in-memory Store with the semantics of the Stalwart driver:
// names are unique per server, an address belongs to one principal, and
// unmanaged principals (added with AddUnmanaged) are never listed. It is
// safe for concurrent use.
type Memory struct {
	mu        sync.Mutex
	managed   map[Key]Principal
	unmanaged map[string]Principal
	// Fail, when set, is consulted before every call with its operation
	// ("list", "create", "update", "delete") and the principal name; a
	// non-nil result fails the call.
	Fail  func(op, name string) error
	calls int
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{managed: map[Key]Principal{}, unmanaged: map[string]Principal{}}
}

// AddUnmanaged adds a principal Concord does not manage.
func (m *Memory) AddUnmanaged(p Principal) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.Normalize()
	m.unmanaged[p.Name] = p
}

// Calls returns the number of mutating calls (create, update, delete).
func (m *Memory) Calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// Get returns a managed principal.
func (m *Memory) Get(kind Kind, name string) (Principal, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.managed[Key{kind, strings.ToLower(name)}]
	return p, ok
}

// Unmanaged returns the unmanaged principal named name.
func (m *Memory) Unmanaged(name string) (Principal, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.unmanaged[strings.ToLower(name)]
	return p, ok
}

func (m *Memory) fail(op, name string) error {
	if m.Fail == nil {
		return nil
	}
	return m.Fail(op, name)
}

// List implements Store.
func (m *Memory) List(ctx context.Context) ([]Principal, error) {
	if err := ctx.Err(); err != nil {
		return nil, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.fail("list", ""); err != nil {
		return nil, err
	}
	out := make([]Principal, 0, len(m.managed))
	for key := range m.managed {
		listed := clone(m.managed[key])
		listed.Secrets, listed.Shares = nil, nil // like the server: only the digests come back
		out = append(out, listed)
	}
	slices.SortFunc(out, func(a, b Principal) int { return strings.Compare(string(a.Kind)+a.Name, string(b.Kind)+b.Name) })
	return out, nil
}

func clone(p Principal) Principal {
	p.Emails, p.Members, p.Secrets, p.Shares = slices.Clone(p.Emails), slices.Clone(p.Members), slices.Clone(p.Secrets), slices.Clone(p.Shares)
	return p
}

// taken reports whether an address of p belongs to another principal.
func (m *Memory) taken(p *Principal) bool {
	for _, set := range []map[Key]Principal{m.managed, keyed(m.unmanaged)} {
		for key := range set {
			if key.Name == p.Name {
				continue
			}
			for _, e := range p.Emails {
				if slices.Contains(set[key].Emails, e) {
					return true
				}
			}
		}
	}
	return false
}

func keyed(in map[string]Principal) map[Key]Principal {
	out := make(map[Key]Principal, len(in))
	for name := range in {
		principal := in[name]
		out[principal.Key()] = principal
	}
	return out
}

// exists reports whether any principal has name.
func (m *Memory) exists(name string) bool {
	if _, ok := m.unmanaged[name]; ok {
		return true
	}
	for k := range m.managed {
		if k.Name == name {
			return true
		}
	}
	return false
}

// Create implements Store.
func (m *Memory) Create(ctx context.Context, principal Principal) error {
	if err := ctx.Err(); err != nil {
		return ErrUnavailable
	}
	principal.Normalize()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if err := m.fail("create", principal.Name); err != nil {
		return err
	}
	if principal.Name == "" || !slices.Contains(Kinds, principal.Kind) {
		return ErrRejected
	}
	if m.exists(principal.Name) || m.taken(&principal) {
		return ErrConflict
	}
	m.managed[principal.Key()] = clone(principal)
	return nil
}

// Update implements Store.
func (m *Memory) Update(ctx context.Context, principal Principal) error {
	if err := ctx.Err(); err != nil {
		return ErrUnavailable
	}
	principal.Normalize()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if err := m.fail("update", principal.Name); err != nil {
		return err
	}
	if _, ok := m.managed[principal.Key()]; !ok {
		return ErrNotFound
	}
	if m.taken(&principal) {
		return ErrConflict
	}
	m.managed[principal.Key()] = clone(principal)
	return nil
}

// Delete implements Store.
func (m *Memory) Delete(ctx context.Context, kind Kind, name string) error {
	if err := ctx.Err(); err != nil {
		return ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	k := Key{kind, strings.ToLower(name)}
	if err := m.fail("delete", k.Name); err != nil {
		return err
	}
	if _, ok := m.managed[k]; !ok {
		return ErrNotFound
	}
	delete(m.managed, k)
	return nil
}
