// Package memory is the in-memory driver of ports.ReputationStore. State
// lives in the process, so breakers and counters are per instance: use it
// for tests and local development (CONCORD_RATELIMIT_DRIVER=memory selects
// it with the in-memory rate limiter), never with more than one replica.
// It passes porttest.RunReputationStoreSuite like the Valkey driver.
package memory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/repstore"
)

// Name is the driver name.
const Name = "memory"

type bucketKey struct {
	subject string
	unit    time.Duration
	start   int64 // unix seconds of the bucket start
}

type bucket struct {
	counts  model.OutcomeCounts
	expires time.Time
}

type volumeKey struct {
	org  model.OrgID
	hour int64
}

type volume struct {
	n       int64
	expires time.Time
}

// Store implements ports.ReputationStore in memory. It is safe for
// concurrent use.
type Store struct {
	mu       sync.Mutex
	buckets  map[bucketKey]bucket
	breakers map[string]model.Breaker
	volumes  map[volumeKey]volume
	calls    int
	// fail, when set, fails every call with model.ErrUnavailable (tests
	// of the fail-closed paths).
	fail bool
}

var _ ports.ReputationStore = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	return &Store{buckets: map[bucketKey]bucket{}, breakers: map[string]model.Breaker{}, volumes: map[volumeKey]volume{}}
}

// SetUnavailable makes every later call fail with model.ErrUnavailable
// (true) or work again (false), to exercise fail-closed callers.
func (s *Store) SetUnavailable(down bool) {
	s.mu.Lock()
	s.fail = down
	s.mu.Unlock()
}

// enter checks the context and the outage switch; s.mu must be held.
func (s *Store) enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reputation memory: %w", err)
	}
	if s.fail {
		return fmt.Errorf("reputation memory: %w", model.ErrUnavailable)
	}
	s.calls++
	return nil
}

// sweep drops expired entries now and then; s.mu must be held.
func (s *Store) sweep(now time.Time) {
	if s.calls%1024 != 0 {
		return
	}
	for k, b := range s.buckets {
		if !now.Before(b.expires) {
			delete(s.buckets, k)
		}
	}
	for k, v := range s.volumes {
		if !now.Before(v.expires) {
			delete(s.volumes, k)
		}
	}
}

// AddOutcomes implements ports.ReputationStore.
func (s *Store) AddOutcomes(ctx context.Context, subj model.ReputationSubject, observedAt time.Time, outcomes model.OutcomeCounts) error {
	if err := subj.Validate(); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if err := repstore.ValidTime(observedAt); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if !outcomes.Valid() {
		return model.Invalid("counts", "must not be negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return err
	}
	s.sweep(observedAt)
	key := subj.Key()
	for _, unit := range []time.Duration{time.Minute, time.Hour} {
		start := observedAt.Truncate(unit)
		k := bucketKey{subject: key, unit: unit, start: start.Unix()}
		b, ok := s.buckets[k]
		if !ok || !observedAt.Before(b.expires) {
			b = bucket{}
		}
		b.counts = b.counts.Add(outcomes)
		b.expires = start.Add(retention(unit))
		s.buckets[k] = b
	}
	return nil
}

func retention(unit time.Duration) time.Duration {
	if unit == time.Minute {
		return ports.ReputationMinuteRetention
	}
	return ports.ReputationHourRetention
}

// Counts implements ports.ReputationStore.
func (s *Store) Counts(ctx context.Context, subj model.ReputationSubject, now time.Time, window time.Duration) (model.OutcomeCounts, error) {
	if err := subj.Validate(); err != nil {
		return model.OutcomeCounts{}, err //nolint:wrapcheck // a validation error
	}
	if err := repstore.ValidTime(now); err != nil {
		return model.OutcomeCounts{}, err //nolint:wrapcheck // a validation error
	}
	starts, unit, err := repstore.BucketStarts(now, window)
	if err != nil {
		return model.OutcomeCounts{}, err //nolint:wrapcheck // a validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return model.OutcomeCounts{}, err
	}
	var sum model.OutcomeCounts
	key := subj.Key()
	for _, start := range starts {
		if b, ok := s.buckets[bucketKey{subject: key, unit: unit, start: start}]; ok && now.Before(b.expires) {
			sum = sum.Add(b.counts)
		}
	}
	return sum, nil
}

// GetBreaker implements ports.ReputationStore.
func (s *Store) GetBreaker(ctx context.Context, subj model.ReputationSubject) (model.Breaker, error) {
	if err := subj.Validate(); err != nil {
		return model.Breaker{}, err //nolint:wrapcheck // a validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return model.Breaker{}, err
	}
	if b, ok := s.breakers[subj.Key()]; ok {
		return b, nil
	}
	return model.ClosedBreaker(subj), nil
}

// SwapBreaker implements ports.ReputationStore.
func (s *Store) SwapBreaker(ctx context.Context, next model.Breaker) (model.Breaker, bool, error) {
	if err := repstore.ValidateBreaker(next); err != nil {
		return model.Breaker{}, false, err //nolint:wrapcheck // a validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return model.Breaker{}, false, err
	}
	key := next.Subject.Key()
	if cur := s.breakers[key]; cur.Version != next.Version {
		return model.Breaker{}, false, nil
	}
	next.Version++
	s.breakers[key] = next
	return next, true, nil
}

// ListBreakers implements ports.ReputationStore.
func (s *Store) ListBreakers(ctx context.Context, org model.OrgID) ([]model.Breaker, error) {
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	keys := make([]string, 0)
	for k := range s.breakers {
		if b := s.breakers[k]; b.Subject.OrgID == org && b.Subject.Scope != model.ScopePool {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if len(keys) > model.MaxBreakersPerOrg {
		keys = keys[:model.MaxBreakersPerOrg]
	}
	out := make([]model.Breaker, len(keys))
	for i, k := range keys {
		out[i] = s.breakers[k]
	}
	return out, nil
}

// DueBreakers implements ports.ReputationStore.
func (s *Store) DueBreakers(ctx context.Context, now time.Time, limit int) ([]model.ReputationSubject, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	var due []model.Breaker
	for k := range s.breakers {
		if b := s.breakers[k]; b.State == model.BreakerOpen && !b.ReviewRequired && !b.CooldownUntil.After(now) {
			due = append(due, b)
		}
	}
	slices.SortFunc(due, func(a, b model.Breaker) int {
		if c := a.CooldownUntil.Compare(b.CooldownUntil); c != 0 {
			return c
		}
		return strings.Compare(a.Subject.Key(), b.Subject.Key())
	})
	out := make([]model.ReputationSubject, 0, min(len(due), limit))
	for i := range due {
		if len(out) == limit {
			break
		}
		out = append(out, due[i].Subject)
	}
	return out, nil
}

// AdmitVolume implements ports.ReputationStore.
func (s *Store) AdmitVolume(ctx context.Context, org model.OrgID, admittedAt time.Time, n, limit int64) (bool, int64, error) {
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return false, 0, err //nolint:wrapcheck // a validation error
	}
	if err := repstore.ValidTime(admittedAt); err != nil {
		return false, 0, err //nolint:wrapcheck // a validation error
	}
	if n <= 0 || limit < 0 {
		return false, 0, model.Invalid("n", "must be positive (and the limit not negative)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return false, 0, err
	}
	s.sweep(admittedAt)
	hour := admittedAt.Truncate(time.Hour)
	k := volumeKey{org: org, hour: hour.Unix()}
	v, ok := s.volumes[k]
	if !ok || !admittedAt.Before(v.expires) {
		v = volume{}
	}
	if limit > 0 && v.n+n > limit {
		return false, v.n, nil
	}
	v.n += n
	v.expires = hour.Add(ports.ReputationVolumeRetention)
	s.volumes[k] = v
	return true, v.n, nil
}

// HourlyVolumes implements ports.ReputationStore.
func (s *Store) HourlyVolumes(ctx context.Context, org model.OrgID, from, until time.Time) ([]int64, error) {
	hours, err := repstore.VolumeHours(org, from, until)
	if err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.enter(ctx); err != nil {
		return nil, err
	}
	out := make([]int64, len(hours))
	for i, h := range hours {
		if v, ok := s.volumes[volumeKey{org: org, hour: h}]; ok && until.Before(v.expires) {
			out[i] = v.n
		}
	}
	return out, nil
}
