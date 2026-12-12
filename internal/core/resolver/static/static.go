// Package static is a map-backed ports.Resolver for tests and local
// development. Names are compared case-insensitively without a trailing dot.
// Failures are injected per name with SetError.
package static

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name.
const Name = "static"

// maxCNAMEHops bounds the CNAME chain LookupTXT follows.
const maxCNAMEHops = 8

// Resolver answers lookups from in-memory tables. It is safe for concurrent
// use; the zero value is not usable, call New.
type Resolver struct {
	mu      sync.RWMutex
	txt     map[string][]string
	mx      map[string][]model.MX
	cname   map[string]string
	srv     map[string][]model.SRV
	ips     map[string][]netip.Addr
	errs    map[string]error
	lookups int
}

var (
	_ ports.Resolver     = (*Resolver)(nil)
	_ ports.HostResolver = (*Resolver)(nil)
)

// New returns an empty resolver: every lookup is model.ErrNotFound.
func New() *Resolver {
	return &Resolver{
		txt:   map[string][]string{},
		mx:    map[string][]model.MX{},
		cname: map[string]string{},
		srv:   map[string][]model.SRV{},
		ips:   map[string][]netip.Addr{},
		errs:  map[string]error{},
	}
}

func key(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

// SetTXT replaces the TXT records at name (no values removes them).
func (r *Resolver) SetTXT(name string, values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(values) == 0 {
		delete(r.txt, key(name))
		return
	}
	r.txt[key(name)] = slices.Clone(values)
}

// SetMX replaces the MX records at name (no records removes them).
func (r *Resolver) SetMX(name string, records ...model.MX) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(records) == 0 {
		delete(r.mx, key(name))
		return
	}
	r.mx[key(name)] = slices.Clone(records)
}

// SetSRV replaces the SRV records at name (no records removes them).
func (r *Resolver) SetSRV(name string, records ...model.SRV) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(records) == 0 {
		delete(r.srv, key(name))
		return
	}
	r.srv[key(name)] = slices.Clone(records)
}

// SetCNAME sets the CNAME target of name (an empty target removes it).
func (r *Resolver) SetCNAME(name, target string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if target == "" {
		delete(r.cname, key(name))
		return
	}
	r.cname[key(name)] = target
}

// SetIP replaces the A and AAAA records of name (no addresses removes them).
func (r *Resolver) SetIP(name string, addrs ...netip.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(addrs) == 0 {
		delete(r.ips, key(name))
		return
	}
	r.ips[key(name)] = slices.Clone(addrs)
}

// SetError makes every lookup of name fail with err (nil clears it).
func (r *Resolver) SetError(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.errs, key(name))
		return
	}
	r.errs[key(name)] = err
}

// Lookups returns the number of lookups served so far.
func (r *Resolver) Lookups() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lookups
}

func (r *Resolver) begin(ctx context.Context, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("resolver static: %w", err)
	}
	r.mu.Lock()
	r.lookups++
	r.mu.Unlock()
	k := key(name)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if err := r.errs[k]; err != nil {
		return "", err
	}
	return k, nil
}

// LookupTXT implements ports.Resolver. A name without TXT records but with a
// CNAME answers with the TXT records at the CNAME's target.
func (r *Resolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	k, err := r.begin(ctx, name)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	// Like a recursive resolver, follow a CNAME chain to the TXT records at
	// its end (a bounded number of hops, so a loop ends).
	for range maxCNAMEHops {
		if v, ok := r.txt[k]; ok {
			return slices.Clone(v), nil
		}
		target, ok := r.cname[k]
		if !ok {
			break
		}
		k = key(target)
		if err := r.errs[k]; err != nil {
			return nil, err
		}
	}
	return nil, model.ErrNotFound
}

// LookupMX implements ports.Resolver. Records are sorted by preference.
func (r *Resolver) LookupMX(ctx context.Context, name string) ([]model.MX, error) {
	k, err := r.begin(ctx, name)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.mx[k]
	if !ok {
		return nil, model.ErrNotFound
	}
	out := slices.Clone(v)
	slices.SortStableFunc(out, func(a, b model.MX) int { return int(a.Preference) - int(b.Preference) })
	for i := range out {
		out[i].Host = strings.TrimSuffix(out[i].Host, ".")
	}
	return out, nil
}

// LookupCNAME implements ports.Resolver.
func (r *Resolver) LookupCNAME(ctx context.Context, name string) (string, error) {
	k, err := r.begin(ctx, name)
	if err != nil {
		return "", err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.cname[k]
	if !ok {
		return "", model.ErrNotFound
	}
	return strings.TrimSuffix(v, "."), nil
}

// LookupSRV implements ports.Resolver. Records are sorted by priority.
func (r *Resolver) LookupSRV(ctx context.Context, name string) ([]model.SRV, error) {
	k, err := r.begin(ctx, name)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.srv[k]
	if !ok {
		return nil, model.ErrNotFound
	}
	out := slices.Clone(v)
	slices.SortStableFunc(out, func(a, b model.SRV) int { return int(a.Priority) - int(b.Priority) })
	for i := range out {
		out[i].Target = model.NormalizeSRVTarget(out[i].Target)
	}
	return out, nil
}

// LookupIP implements ports.HostResolver.
func (r *Resolver) LookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	k, err := r.begin(ctx, host)
	if err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.ips[k]
	if !ok {
		return nil, model.ErrNotFound
	}
	return slices.Clone(v), nil
}
