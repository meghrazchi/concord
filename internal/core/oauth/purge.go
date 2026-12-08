package oauth

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/ports"
)

// Purge runs one purge pass: unused and idle clients, and codes, tokens and
// grants dead for longer than Retention. Every replica may run it; the
// deletes are idempotent.
func (s *Service) Purge(ctx context.Context) (ports.OAuthPurged, error) {
	now := s.d.Clock.Now()
	r, err := s.d.Store.PurgeOAuth(ctx, ports.OAuthPurge{
		Now:                 now,
		UnusedClientsBefore: now.Add(-s.cfg.UnusedClientTTL),
		IdleClientsBefore:   now.Add(-s.cfg.IdleClientTTL),
		DeadBefore:          now.Add(-s.cfg.Retention),
		Limit:               s.cfg.PurgeBatch,
	})
	if err != nil {
		return ports.OAuthPurged{}, fmt.Errorf("oauth: purge: %w", err)
	}
	return r, nil
}

// full reports whether a pass hit the batch bound for any kind.
func (s *Service) full(r ports.OAuthPurged) bool {
	b := s.cfg.PurgeBatch
	return r.Clients >= b || r.Grants >= b || r.Codes >= b || r.Tokens >= b
}

// Run purges every PurgeInterval until ctx ends, continuing at once while a
// pass is full. It returns nil on cancellation.
func (s *Service) Run(ctx context.Context) error {
	timer := time.NewTimer(s.cfg.PurgeInterval)
	defer timer.Stop()
	for {
		r, err := s.Purge(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			s.d.Logger.WarnContext(ctx, "oauth purge failed", "error", err)
		} else if s.full(r) {
			continue
		}
		timer.Reset(s.cfg.PurgeInterval)
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
	}
}
