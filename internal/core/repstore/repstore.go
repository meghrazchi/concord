// Package repstore holds what every ports.ReputationStore driver shares:
// the bucket and range rules and the validation of stored breakers. The
// drivers live in the subpackages memory and valkey.
package repstore

import (
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ValidTime requires a set time after the Unix epoch.
func ValidTime(t time.Time) error {
	if t.IsZero() || t.Unix() < 0 {
		return model.Invalid("time", "is required")
	}
	return nil
}

// BucketStarts returns the unix starts of the buckets a window ending at
// now covers and their unit (the rule every driver shares): minute buckets
// for windows up to an hour, otherwise hour buckets.
func BucketStarts(now time.Time, window time.Duration) ([]int64, time.Duration, error) {
	if window <= 0 || window > ports.ReputationMaxHours*time.Hour {
		return nil, 0, model.Invalid("window", "must be positive and at most 8 days")
	}
	unit := time.Hour
	if window <= time.Hour {
		unit = time.Minute
	}
	first := now.Add(-window).Add(unit).Truncate(unit)
	if window%unit != 0 {
		first = now.Add(-window).Truncate(unit)
	}
	var out []int64
	for t := first; !t.After(now); t = t.Add(unit) {
		out = append(out, t.Unix())
	}
	return out, unit, nil
}

// ValidateBreaker checks a breaker before it is stored (shared by the
// drivers).
func ValidateBreaker(b model.Breaker) error {
	if err := b.Subject.Validate(); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if b.Subject.Scope == model.ScopePool {
		return model.Invalid("subject", "pools have no breaker")
	}
	if !b.State.Valid() || b.Version < 0 || b.Trips < 0 || !b.Probe.Valid() {
		return model.Invalid("breaker", "has an invalid state, version, trip count or probe")
	}
	return nil
}

// VolumeHours validates a HourlyVolumes call and returns the unix starts
// of its hours (shared by the drivers).
func VolumeHours(org model.OrgID, from, to time.Time) ([]int64, error) {
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	if err := ValidTime(from); err != nil {
		return nil, err
	}
	first, last := from.Truncate(time.Hour), to.Truncate(time.Hour)
	if last.Before(first) || last.Sub(first) > ports.ReputationMaxHours*time.Hour {
		return nil, model.Invalid("range", "must be ordered and at most 8 days")
	}
	out := make([]int64, 0, int(last.Sub(first)/time.Hour))
	for t := first; t.Before(last); t = t.Add(time.Hour) {
		out = append(out, t.Unix())
	}
	return out, nil
}
