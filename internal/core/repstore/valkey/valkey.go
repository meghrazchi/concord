// Package valkey is the Valkey driver of ports.ReputationStore (selected
// with CONCORD_RATELIMIT_DRIVER=valkey). State is shared by every replica:
// a breaker tripped by one replica's delivery results pauses sends on all
// of them, and the volume counted by one replica is the baseline of all.
//
// It runs on the rate limiter's client (ratelimit/valkey Limiter.Run), so
// it shares that client's connection pool, call timeout and failure
// breaker, and fails closed exactly like it: an unreachable, slow or
// failing server is model.ErrUnavailable.
//
// Layout (every key under Prefix, "rep:" by default):
//
//	c:<subject>:m:<unix minute>  hash d,b,h,c,f (delivered, bounced, hard,
//	                            complained, deferred); expires
//	                            ReputationMinuteRetention after the minute
//	                            (relative to the caller's time)
//	c:<subject>:h:<unix hour>    the same per hour; ReputationHourRetention
//	b:<subject>                 hash s (breaker JSON), v (version)
//	open                        sorted set: open breakers without review,
//	                            scored by the end of their cool-down (ms)
//	o:<org id>                  set of the organization's breaker subjects
//	v:<org id>:<unix hour>      the hour's admitted recipients;
//	                            ReputationVolumeRetention
//
// Every multi-key change is one Lua script, so concurrent replicas never
// see half of it. Subjects, organization IDs and pool names are validated
// to [A-Za-z0-9_-] parts before they become keys.
package valkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	vk "github.com/valkey-io/valkey-go"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/repstore"
)

// Name is the driver name.
const Name = "valkey"

// DefaultPrefix namespaces every key.
const DefaultPrefix = "rep:"

// Runner runs fn with a Valkey client under a timeout and failure breaker
// (ratelimit/valkey *Limiter).
type Runner interface {
	// Run calls fn; every failure that is not the caller's cancellation
	// is model.ErrUnavailable.
	Run(ctx context.Context, fn func(ctx context.Context, c vk.Client) error) error
}

// Store implements ports.ReputationStore on Valkey. It is safe for
// concurrent use.
type Store struct {
	run    Runner
	prefix string
}

var _ ports.ReputationStore = (*Store)(nil)

// New returns a store on run's client; an empty prefix uses DefaultPrefix.
func New(run Runner, prefix string) (*Store, error) {
	if run == nil {
		return nil, errors.New("reputation valkey: a runner is required")
	}
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &Store{run: run, prefix: prefix}, nil
}

var (
	addScript = vk.NewLuaScript(`
for i = 1, 2 do
  local k = KEYS[i]
  redis.call('HINCRBY', k, 'd', ARGV[3])
  redis.call('HINCRBY', k, 'b', ARGV[4])
  redis.call('HINCRBY', k, 'h', ARGV[5])
  redis.call('HINCRBY', k, 'c', ARGV[6])
  redis.call('HINCRBY', k, 'f', ARGV[7])
  redis.call('PEXPIRE', k, ARGV[i])
end
return 1
`)
	countScript = vk.NewLuaScript(`
local s = {0, 0, 0, 0, 0}
for _, k in ipairs(KEYS) do
  local v = redis.call('HMGET', k, 'd', 'b', 'h', 'c', 'f')
  for i = 1, 5 do
    s[i] = s[i] + (tonumber(v[i]) or 0)
  end
end
return s
`)
	// KEYS: breaker hash, open set, org set (or the breaker hash again for
	// a subject without an organization). ARGV: expected version, JSON,
	// member, due score (ms, -1 when not due-listed), keep-for (ms, 0:
	// forever).
	swapScript = vk.NewLuaScript(`
local cur = tonumber(redis.call('HGET', KEYS[1], 'v')) or 0
if cur ~= tonumber(ARGV[1]) then
  return -1
end
local nv = cur + 1
redis.call('HSET', KEYS[1], 's', ARGV[2], 'v', nv)
if tonumber(ARGV[4]) >= 0 then
  redis.call('ZADD', KEYS[2], ARGV[4], ARGV[3])
else
  redis.call('ZREM', KEYS[2], ARGV[3])
end
if KEYS[3] ~= KEYS[1] then
  redis.call('SADD', KEYS[3], ARGV[3])
end
if tonumber(ARGV[5]) > 0 then
  redis.call('PEXPIRE', KEYS[1], ARGV[5])
else
  redis.call('PERSIST', KEYS[1])
end
return nv
`)
	// KEYS: org set. ARGV: breaker key prefix, limit. Returns member,
	// JSON, version triples of the members whose breaker still exists.
	listScript = vk.NewLuaScript(`
local out = {}
local members = redis.call('SMEMBERS', KEYS[1])
table.sort(members)
local n = 0
for _, m in ipairs(members) do
  if n >= tonumber(ARGV[2]) then break end
  local v = redis.call('HMGET', ARGV[1] .. m, 's', 'v')
  if v[1] then
    table.insert(out, m)
    table.insert(out, v[1])
    table.insert(out, v[2])
    n = n + 1
  else
    redis.call('SREM', KEYS[1], m)
  end
end
return out
`)
	// KEYS: the hour's counter. ARGV: n, limit (0: none), time to live (ms).
	admitScript = vk.NewLuaScript(`
local cur = tonumber(redis.call('GET', KEYS[1])) or 0
local n = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
if limit > 0 and cur + n > limit then
  return {0, cur}
end
cur = redis.call('INCRBY', KEYS[1], n)
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return {1, cur}
`)
)

func (s *Store) bucketKey(subject string, unit time.Duration, start int64) string {
	u := "h"
	if unit == time.Minute {
		u = "m"
	}
	return s.prefix + "c:" + subject + ":" + u + ":" + strconv.FormatInt(start, 10)
}

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

// ttl is the time to live, in ms, of a key that expires at end, seen from
// at. Expiry is relative so that it follows the core's clock, not the
// server's (like the rate limiter's windows).
func ttl(at, end time.Time) string { return strconv.FormatInt(max(end.Sub(at).Milliseconds(), 1), 10) }

func i64(n int64) string { return strconv.FormatInt(n, 10) }

// AddOutcomes implements ports.ReputationStore.
func (s *Store) AddOutcomes(ctx context.Context, subj model.ReputationSubject, occurredAt time.Time, counts model.OutcomeCounts) error {
	if err := subj.Validate(); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if err := repstore.ValidTime(occurredAt); err != nil {
		return err //nolint:wrapcheck // a validation error
	}
	if !counts.Valid() {
		return model.Invalid("counts", "must not be negative")
	}
	key := subj.Key()
	minute, hour := occurredAt.Truncate(time.Minute), occurredAt.Truncate(time.Hour)
	keys := []string{s.bucketKey(key, time.Minute, minute.Unix()), s.bucketKey(key, time.Hour, hour.Unix())}
	args := []string{
		ttl(occurredAt, minute.Add(ports.ReputationMinuteRetention)), ttl(occurredAt, hour.Add(ports.ReputationHourRetention)),
		i64(counts.Delivered), i64(counts.Bounced), i64(counts.HardBounced), i64(counts.Complained), i64(counts.Deferred),
	}
	return s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		return addScript.Exec(ctx, cl, keys, args).Error()
	})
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
	key := subj.Key()
	keys := make([]string, len(starts))
	for i, st := range starts {
		keys[i] = s.bucketKey(key, unit, st)
	}
	var counts []int64
	err = s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		counts, err = countScript.Exec(ctx, cl, keys, nil).AsIntSlice()
		if err == nil && len(counts) != 5 {
			err = errors.New("unexpected script reply")
		}
		return err
	})
	if err != nil {
		return model.OutcomeCounts{}, err
	}
	return model.OutcomeCounts{Delivered: counts[0], Bounced: counts[1], HardBounced: counts[2], Complained: counts[3], Deferred: counts[4]}, nil
}

// breakerJSON is the stored form of a breaker (without its subject and
// version, which are the key and a field).
type breakerJSON struct {
	State          string    `json:"state"`
	Cause          string    `json:"cause,omitempty"`
	Since          time.Time `json:"since"`
	CooldownUntil  time.Time `json:"cooldown_until"`
	Trips          int       `json:"trips"`
	LastTripAt     time.Time `json:"last_trip_at"`
	ReviewRequired bool      `json:"review_required,omitempty"`
	ExemptUntil    time.Time `json:"exempt_until"`
	Probe          [5]int64  `json:"probe"`
}

func encodeBreaker(b model.Breaker) (string, error) {
	raw, err := json.Marshal(breakerJSON{
		State: string(b.State), Cause: string(b.Cause), Since: b.Since.UTC(), CooldownUntil: b.CooldownUntil.UTC(),
		Trips: b.Trips, LastTripAt: b.LastTripAt.UTC(), ReviewRequired: b.ReviewRequired,
		ExemptUntil: b.ExemptUntil.UTC(),
		Probe:       [5]int64{b.Probe.Delivered, b.Probe.Bounced, b.Probe.HardBounced, b.Probe.Complained, b.Probe.Deferred},
	})
	if err != nil {
		return "", fmt.Errorf("reputation valkey: encoding breaker: %w", err)
	}
	return string(raw), nil
}

func decodeBreaker(subj model.ReputationSubject, raw, version string) (model.Breaker, error) {
	var j breakerJSON
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		return model.Breaker{}, fmt.Errorf("reputation valkey: %w: malformed breaker", model.ErrUnavailable)
	}
	parsedVersion, err := strconv.ParseInt(version, 10, 64)
	if err != nil {
		return model.Breaker{}, fmt.Errorf("reputation valkey: %w: malformed breaker version", model.ErrUnavailable)
	}
	breaker := model.Breaker{
		Subject: subj, State: model.BreakerState(j.State), Cause: model.BreakerCause(j.Cause),
		Since: zeroUTC(j.Since), CooldownUntil: zeroUTC(j.CooldownUntil), Trips: j.Trips,
		LastTripAt: zeroUTC(j.LastTripAt), ReviewRequired: j.ReviewRequired, ExemptUntil: zeroUTC(j.ExemptUntil),
		Probe: model.OutcomeCounts{
			Delivered: j.Probe[0], Bounced: j.Probe[1], HardBounced: j.Probe[2], Complained: j.Probe[3], Deferred: j.Probe[4],
		},
		Version: parsedVersion,
	}
	if !breaker.State.Valid() {
		return model.Breaker{}, fmt.Errorf("reputation valkey: %w: unknown breaker state", model.ErrUnavailable)
	}
	return breaker, nil
}

// zeroUTC keeps a zero time zero (JSON round-trips it as year 1 UTC).
func zeroUTC(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC()
}

// GetBreaker implements ports.ReputationStore.
func (s *Store) GetBreaker(ctx context.Context, subj model.ReputationSubject) (model.Breaker, error) {
	if err := subj.Validate(); err != nil {
		return model.Breaker{}, err //nolint:wrapcheck // a validation error
	}
	var vals []vk.ValkeyMessage
	err := s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		vals, err = cl.Do(ctx, cl.B().Hmget().Key(s.prefix+"b:"+subj.Key()).Field("s", "v").Build()).ToArray()
		return err //nolint:wrapcheck // call wraps it
	})
	if err != nil {
		return model.Breaker{}, err
	}
	if len(vals) != 2 {
		return model.Breaker{}, fmt.Errorf("reputation valkey: %w: unexpected reply", model.ErrUnavailable)
	}
	raw, err := vals[0].ToString()
	if vk.IsValkeyNil(err) {
		return model.ClosedBreaker(subj), nil
	}
	ver, verr := vals[1].ToString()
	if err != nil || verr != nil {
		return model.Breaker{}, fmt.Errorf("reputation valkey: %w: unexpected reply", model.ErrUnavailable)
	}
	return decodeBreaker(subj, raw, ver)
}

// breakerTTL keeps a closed breaker without recent trips for this long,
// so the trip memory survives but idle subjects disappear.
const breakerTTL = 30 * 24 * time.Hour

// SwapBreaker implements ports.ReputationStore.
func (s *Store) SwapBreaker(ctx context.Context, next model.Breaker) (model.Breaker, bool, error) {
	if err := repstore.ValidateBreaker(next); err != nil {
		return model.Breaker{}, false, err //nolint:wrapcheck // a validation error
	}
	raw, err := encodeBreaker(next)
	if err != nil {
		return model.Breaker{}, false, err
	}
	member := next.Subject.Key()
	due := int64(-1)
	if next.State == model.BreakerOpen && !next.ReviewRequired {
		due = max(next.CooldownUntil.UnixMilli(), 0)
	}
	keep := int64(0)
	if next.State == model.BreakerClosed {
		keep = breakerTTL.Milliseconds()
	}
	keys := []string{s.prefix + "b:" + member, s.prefix + "open", s.prefix + "o:" + string(next.Subject.OrgID)}
	args := []string{i64(next.Version), raw, member, i64(due), i64(keep)}
	var newVersion int64
	err = s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		newVersion, err = swapScript.Exec(ctx, cl, keys, args).AsInt64()
		return err //nolint:wrapcheck // call wraps it
	})
	if err != nil {
		return model.Breaker{}, false, err
	}
	if newVersion < 0 {
		return model.Breaker{}, false, nil
	}
	next.Version = newVersion
	return next, true, nil
}

// ListBreakers implements ports.ReputationStore.
func (s *Store) ListBreakers(ctx context.Context, org model.OrgID) ([]model.Breaker, error) {
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	var vals []string
	err := s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		vals, err = listScript.Exec(ctx, cl, []string{s.prefix + "o:" + string(org)},
			[]string{s.prefix + "b:", strconv.Itoa(model.MaxBreakersPerOrg)}).AsStrSlice()
		return err //nolint:wrapcheck // call wraps it
	})
	if err != nil {
		return nil, err
	}
	if len(vals)%3 != 0 {
		return nil, fmt.Errorf("reputation valkey: %w: unexpected reply", model.ErrUnavailable)
	}
	out := make([]model.Breaker, 0, len(vals)/3)
	for i := 0; i < len(vals); i += 3 {
		subj, err := model.ParseReputationSubject(vals[i])
		if err != nil || subj.OrgID != org {
			continue
		}
		b, err := decodeBreaker(subj, vals[i+1], vals[i+2])
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b model.Breaker) int {
		ak, bk := a.Subject.Key(), b.Subject.Key()
		switch {
		case ak < bk:
			return -1
		case ak > bk:
			return 1
		}
		return 0
	})
	return out, nil
}

// DueBreakers implements ports.ReputationStore.
func (s *Store) DueBreakers(ctx context.Context, now time.Time, limit int) ([]model.ReputationSubject, error) {
	if limit <= 0 {
		return nil, model.Invalid("limit", "must be positive")
	}
	var members []string
	err := s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		members, err = cl.Do(ctx, cl.B().Zrangebyscore().Key(s.prefix+"open").Min("-inf").Max(ms(now)).
			Limit(0, int64(limit)).Build()).AsStrSlice()
		return err //nolint:wrapcheck // call wraps it
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.ReputationSubject, 0, len(members))
	for _, m := range members {
		if subj, err := model.ParseReputationSubject(m); err == nil {
			out = append(out, subj)
		}
	}
	return out, nil
}

func (s *Store) volumeKey(org model.OrgID, hour int64) string {
	return s.prefix + "v:" + string(org) + ":" + strconv.FormatInt(hour, 10)
}

// AdmitVolume implements ports.ReputationStore.
func (s *Store) AdmitVolume(ctx context.Context, org model.OrgID, sendTime time.Time, n, limit int64) (bool, int64, error) {
	if _, err := model.ParseOrgID(string(org)); err != nil {
		return false, 0, err //nolint:wrapcheck // a validation error
	}
	if err := repstore.ValidTime(sendTime); err != nil {
		return false, 0, err //nolint:wrapcheck // a validation error
	}
	if n <= 0 || limit < 0 {
		return false, 0, model.Invalid("n", "must be positive (and the limit not negative)")
	}
	hour := sendTime.Truncate(time.Hour)
	var reply []int64
	err := s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		var err error
		reply, err = admitScript.Exec(ctx, cl, []string{s.volumeKey(org, hour.Unix())},
			[]string{i64(n), i64(limit), ttl(sendTime, hour.Add(ports.ReputationVolumeRetention))}).AsIntSlice()
		if err == nil && len(reply) != 2 {
			err = errors.New("unexpected script reply")
		}
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return reply[0] == 1, reply[1], nil
}

// HourlyVolumes implements ports.ReputationStore.
func (s *Store) HourlyVolumes(ctx context.Context, org model.OrgID, from, to time.Time) ([]int64, error) {
	hours, err := repstore.VolumeHours(org, from, to)
	if err != nil {
		return nil, err //nolint:wrapcheck // a validation error
	}
	out := make([]int64, len(hours))
	if len(hours) == 0 {
		return out, nil
	}
	keys := make([]string, len(hours))
	for i, h := range hours {
		keys[i] = s.volumeKey(org, h)
	}
	err = s.call(ctx, func(ctx context.Context, cl vk.Client) error {
		vals, err := cl.Do(ctx, cl.B().Mget().Key(keys...).Build()).ToArray()
		if err != nil {
			return err //nolint:wrapcheck // call wraps it
		}
		if len(vals) != len(keys) {
			return errors.New("unexpected reply")
		}
		for i := range vals {
			n, err := vals[i].AsInt64()
			switch {
			case vk.IsValkeyNil(err):
			case err != nil:
				return err //nolint:wrapcheck // call wraps it
			default:
				out[i] = n
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// call runs fn through the runner; an error fn returns that the runner did
// not classify already is wrapped as model.ErrUnavailable.
func (s *Store) call(ctx context.Context, fn func(context.Context, vk.Client) error) error {
	err := s.run.Run(ctx, fn)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, model.ErrUnavailable) || ctx.Err() != nil:
		return fmt.Errorf("reputation valkey: %w", err)
	default:
		return fmt.Errorf("reputation valkey: %w: %w", model.ErrUnavailable, err)
	}
}
