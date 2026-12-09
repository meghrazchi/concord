package memory

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// egressTable holds the egress inventory and the warmup history.
type egressTable struct {
	mu      sync.Mutex
	ips     map[netip.Addr]model.EgressIP
	history map[egressDay]model.WarmupDecision
}

type egressDay struct {
	id  model.UUID
	day int64
}

// ListEgressIPs implements ports.EgressStore.
func (s *Store) ListEgressIPs(ctx context.Context) ([]model.EgressIP, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("memory: %w", err)
	}
	s.egress.mu.Lock()
	defer s.egress.mu.Unlock()
	out := make([]model.EgressIP, 0, len(s.egress.ips))
	for k := range s.egress.ips {
		out = append(out, s.egress.ips[k])
	}
	slices.SortFunc(out, func(a, b model.EgressIP) int {
		return cmp.Or(cmp.Compare(a.Pool, b.Pool), a.IP.Compare(b.IP))
	})
	if len(out) > model.MaxEgressIPs {
		out = out[:model.MaxEgressIPs]
	}
	return out, nil
}

// PutEgressIP implements ports.EgressStore.
func (s *Store) PutEgressIP(ctx context.Context, ip model.EgressIP) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	if err := ip.Validate(); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if ip.ID == model.NilUUID {
		return model.Invalid("id", "is required")
	}
	s.egress.mu.Lock()
	defer s.egress.mu.Unlock()
	if s.egress.ips == nil {
		s.egress.ips = map[netip.Addr]model.EgressIP{}
	}
	if cur, ok := s.egress.ips[ip.IP]; ok {
		ip.ID = cur.ID
	}
	for k := range s.egress.ips {
		if other := s.egress.ips[k]; other.Hostname == ip.Hostname && other.IP != ip.IP {
			return fmt.Errorf("memory: egress hostname %w", model.ErrConflict)
		}
	}
	ip.WarmupStartedAt = utcOrZero(ip.WarmupStartedAt)
	ip.UpdatedAt = utcOrZero(ip.UpdatedAt)
	ip.StageDay = dayOrZero(ip.StageDay)
	s.egress.ips[ip.IP] = ip
	return nil
}

// DecideWarmup implements ports.EgressStore.
func (s *Store) DecideWarmup(ctx context.Context, decision model.WarmupDecision) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("memory: %w", err)
	}
	if err := decision.Validate(); err != nil {
		return false, err //nolint:wrapcheck // a validation error
	}
	s.egress.mu.Lock()
	defer s.egress.mu.Unlock()
	for addr := range s.egress.ips {
		ip := s.egress.ips[addr]
		if ip.ID != decision.IPID {
			continue
		}
		if ip.WarmupStage != decision.FromStage || !ip.StageDay.Before(decision.Day) {
			return false, nil
		}
		ip.WarmupStage, ip.Status, ip.StageDay, ip.UpdatedAt = decision.ToStage, decision.Status, decision.Day, decision.DecidedAt.UTC()
		s.egress.ips[addr] = ip
		if s.egress.history == nil {
			s.egress.history = map[egressDay]model.WarmupDecision{}
		}
		s.egress.history[egressDay{id: decision.IPID, day: decision.Day.Unix()}] = decision
		return true, nil
	}
	return false, nil
}

// WarmupHistory returns the recorded decision of an IP for a day (tests).
func (s *Store) WarmupHistory(id model.UUID, day int64) (model.WarmupDecision, bool) {
	s.egress.mu.Lock()
	defer s.egress.mu.Unlock()
	d, ok := s.egress.history[egressDay{id: id, day: day}]
	return d, ok
}

func dayOrZero(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return model.Day(t)
}

func utcOrZero(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC()
}
