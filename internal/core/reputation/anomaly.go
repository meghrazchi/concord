package reputation

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// AdmitVolume counts n recipients into org's current hour unless that
// would pass the anomaly limit: max(AnomalyFloor, AnomalyMultiplier × the
// 95th percentile of the organization's hourly volume over the last
// BaselineHours). A refusal holds the organization for review (the volume
// breaker opens with ReviewRequired) and is audited and published as
// sending.paused. While an operator's release exemption lasts, the volume
// is counted without a limit. Store failures are returned (callers fail
// closed).
func (s *Service) AdmitVolume(ctx context.Context, org model.OrgID, n int) (bool, error) {
	if n <= 0 {
		return false, model.Invalid("n", "must be positive")
	}
	now := s.d.Clock.Now()
	vol, err := s.Breaker(ctx, model.VolumeSubject(org))
	if err != nil {
		return false, err
	}
	limit := int64(0)
	if !vol.ExemptUntil.After(now) {
		if limit, err = s.anomalyLimit(ctx, org, now); err != nil {
			return false, err
		}
	}
	ok, _, err := s.d.Store.AdmitVolume(ctx, org, now, int64(n), limit)
	if err != nil {
		return false, fmt.Errorf("reputation: %w", err)
	}
	if !ok {
		if err := s.hold(ctx, org); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// anomalyLimit returns org's anomaly limit, recomputed at most every
// BaselineTTL per replica from the shared hourly volumes.
func (s *Service) anomalyLimit(ctx context.Context, org model.OrgID, now time.Time) (int64, error) {
	s.mu.Lock()
	b, ok := s.baselines[org]
	s.mu.Unlock()
	if ok && now.Sub(b.at) < s.cfg.BaselineTTL && !now.Before(b.at) {
		return b.limit, nil
	}
	hour := now.Truncate(time.Hour)
	vols, err := s.d.Store.HourlyVolumes(ctx, org, hour.Add(-time.Duration(s.cfg.BaselineHours)*time.Hour), hour)
	if err != nil {
		return 0, fmt.Errorf("reputation: baseline: %w", err)
	}
	limit := AnomalyLimit(vols, s.cfg.AnomalyMultiplier, s.cfg.AnomalyFloor)
	s.mu.Lock()
	if len(s.baselines) >= maxCache {
		clear(s.baselines)
	}
	s.baselines[org] = baseline{limit: limit, at: now}
	s.mu.Unlock()
	return limit, nil
}

// AnomalyLimit is max(floor, ceil(multiplier × p95(hourly))), where hours
// without traffic count as zero (so a new organization starts at the
// floor).
func AnomalyLimit(hourly []int64, multiplier float64, floor int64) int64 {
	p := P95(hourly)
	limit := int64(math.Ceil(multiplier * float64(p)))
	return max(limit, floor)
}

// P95 is the nearest-rank 95th percentile (0 for no values).
func P95(values []int64) int64 {
	if len(values) == 0 {
		return 0
	}
	v := slices.Clone(values)
	slices.Sort(v)
	rank := int(math.Ceil(0.95*float64(len(v)))) - 1
	return v[max(rank, 0)]
}

// hold opens org's volume breaker for review (once; a held organization
// stays held).
func (s *Service) hold(ctx context.Context, org model.OrgID) error {
	_, err := s.update(ctx, model.VolumeSubject(org), func(b model.Breaker, now time.Time) (model.Breaker, bool, error) {
		if b.State == model.BreakerOpen {
			return b, false, nil
		}
		return model.Breaker{
			Subject: b.Subject, State: model.BreakerOpen, Cause: model.CauseVolumeSpike, Since: now,
			Trips: b.Trips + 1, LastTripAt: now, ReviewRequired: true,
		}, true, nil
	})
	return err
}
