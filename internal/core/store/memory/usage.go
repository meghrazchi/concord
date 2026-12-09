package memory

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// usageKey identifies one usage_daily row.
type usageKey struct {
	org    model.OrgID
	day    time.Time
	stream model.Stream
}

// MeterUsage implements ports.UsageStore. The store's lock makes every pass
// atomic, so concurrent passes never count a row twice. Sandbox messages
// (test-kind credential) and their events are metered but not counted.
func (s *view) MeterUsage(ctx context.Context, now time.Time, limit int) (model.MeterResult, error) {
	if err := s.live(ctx); err != nil {
		return model.MeterResult{}, err
	}
	if limit <= 0 {
		return model.MeterResult{}, model.Invalid("limit", "must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return model.MeterResult{}, err
	}
	limit = min(limit, ports.MaxMeterBatch)
	s.mu.Lock()
	defer s.mu.Unlock()
	var res model.MeterResult
	msgs := s.pickMessages(limit)
	for _, id := range msgs {
		m := s.messages[id]
		res.Messages++
		if s.sandbox(&m) {
			continue
		}
		k := usageKey{org: m.OrgID, day: model.UTCDay(m.CreatedAt), stream: m.Stream}
		c := s.usage[k]
		c.Messages++
		c.SizeBytes += m.SizeBytes
		s.usage[k] = c
	}
	events := s.pickEvents(limit)
	for i := range events {
		event := &events[i]
		m, ok := s.messages[event.MessageID]
		if !ok {
			continue
		}
		res.Events++
		if s.sandbox(&m) {
			continue
		}
		k := usageKey{org: event.OrgID, day: model.UTCDay(event.OccurredAt), stream: m.Stream}
		c := s.usage[k]
		c.CountEvent(event.Type)
		s.usage[k] = c
	}
	return res, nil
}

// sandbox reports whether m was submitted with a test-kind credential: its
// traffic is not usage (API.md §7). It must be called with s.mu held.
func (s *view) sandbox(m *model.Message) bool {
	c, ok := s.creds[m.CredentialID]
	return ok && c.OrgID == m.OrgID && c.Kind == model.CredentialTest
}

// pickMessages removes and returns up to limit unmetered messages visible
// to the view, oldest first. It must be called with s.mu held.
func (s *view) pickMessages(limit int) []model.MessageID {
	var picked, kept []model.MessageID
	for _, id := range s.unmeteredMsgs {
		if m, ok := s.messages[id]; !ok || (s.tenant != "" && m.OrgID != s.tenant) {
			kept = append(kept, id)
			continue
		}
		picked = append(picked, id)
	}
	slices.SortStableFunc(picked, func(a, b model.MessageID) int {
		ma, mb := s.messages[a], s.messages[b]
		return compareKeys(sortKey{ma.CreatedAt, string(a)}, sortKey{mb.CreatedAt, string(b)})
	})
	if len(picked) > limit {
		kept = append(kept, picked[limit:]...)
		picked = picked[:limit]
	}
	s.unmeteredMsgs = kept
	return picked
}

// pickEvents removes and returns up to limit unmetered events visible to
// the view, oldest first. It must be called with s.mu held.
func (s *view) pickEvents(limit int) []model.Event {
	var picked, kept []model.Event
	for i := range s.unmeteredEvents {
		e := &s.unmeteredEvents[i]
		if s.tenant != "" && e.OrgID != s.tenant {
			kept = append(kept, *e)
			continue
		}
		picked = append(picked, *e)
	}
	slices.SortStableFunc(picked, func(a, b model.Event) int {
		return compareKeys(sortKey{a.OccurredAt, string(a.ID)}, sortKey{b.OccurredAt, string(b.ID)})
	})
	if len(picked) > limit {
		kept = append(kept, picked[limit:]...)
		picked = picked[:limit]
	}
	s.unmeteredEvents = kept
	return picked
}

// ListUsage implements ports.UsageStore.
func (s *view) ListUsage(ctx context.Context, orgID model.OrgID, filter model.UsageFilter) ([]model.UsageDay, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	if err := filter.Validate(); err != nil {
		return nil, fmt.Errorf("memory: list usage: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []model.UsageDay{}
	for k, c := range s.usage {
		if k.org != orgID || k.day.Before(filter.From) || k.day.After(filter.To) ||
			(filter.Stream != model.StreamAll && k.stream != filter.Stream) {
			continue
		}
		out = append(out, model.UsageDay{OrgID: k.org, Day: k.day, Stream: k.stream, Counters: c})
	}
	slices.SortFunc(out, func(a, b model.UsageDay) int {
		if c := a.Day.Compare(b.Day); c != 0 {
			return c
		}
		return cmp.Compare(a.Stream, b.Stream)
	})
	return out, nil
}
