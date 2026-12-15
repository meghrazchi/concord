// Package cronspec evaluates cron expressions and local wall-clock times in
// an IANA time zone with explicit daylight-saving rules. It imports nothing
// from the Mail Core, so any service may use it.
//
// An expression has the five standard fields (minute, hour, day of month,
// month, day of week); descriptors such as @daily, @every and a TZ= prefix
// are refused (the zone is a separate argument, so the time zone of a
// schedule is never hidden in its expression).
//
// The expression is evaluated on the wall clock of the zone, then each
// matching wall-clock time is turned into an instant by ResolveWall, which
// gives a fixed answer in the two ambiguous cases of daylight-saving time:
//
//   - A wall-clock time that happens twice (the clocks go back) fires once,
//     at its first occurrence.
//   - A wall-clock time that does not exist (the clocks go forward) fires
//     once, at the same distance after the clock change as it was past the
//     missing hour: 02:30 on the night 02:00 becomes 03:00 fires at 03:30.
//
// The time zone database is embedded (time/tzdata), so a distroless image
// needs no zoneinfo files.
package cronspec

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // the zone database travels with the binary

	"github.com/robfig/cron/v3"
)

// Limits on input that arrives from tenants.
const (
	// MaxExpressionLength bounds a cron expression.
	MaxExpressionLength = 100
	// MaxZoneNameLength bounds an IANA zone name ("America/Argentina/ComodRivadavia" is 32).
	MaxZoneNameLength = 64
	// maxWallScans bounds the wall-clock times Next skips while they resolve
	// to instants that are not after its argument (a repeated hour at most).
	maxWallScans = 4096
)

var (
	// ErrInvalidExpression: the cron expression is empty, too long or not
	// five valid fields.
	ErrInvalidExpression = errors.New("invalid cron expression")
	// ErrInvalidZone: the time zone is not an IANA zone name.
	ErrInvalidZone = errors.New("invalid time zone")
)

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// Schedule is a parsed cron expression. It is safe for concurrent use.
type Schedule struct {
	expression string
	wall       cron.Schedule
}

// Parse validates expression and returns its schedule. Errors wrap
// ErrInvalidExpression and never echo the input.
func Parse(expression string) (*Schedule, error) {
	trimmed := strings.TrimSpace(expression)
	switch {
	case trimmed == "":
		return nil, fmt.Errorf("%w: is empty", ErrInvalidExpression)
	case len(trimmed) > MaxExpressionLength:
		return nil, fmt.Errorf("%w: is longer than %d characters", ErrInvalidExpression, MaxExpressionLength)
	case strings.HasPrefix(trimmed, "@"), strings.HasPrefix(trimmed, "TZ="), strings.HasPrefix(trimmed, "CRON_TZ="):
		return nil, fmt.Errorf("%w: use five fields; the time zone is a separate setting", ErrInvalidExpression)
	case len(strings.Fields(trimmed)) != 5:
		return nil, fmt.Errorf("%w: needs exactly five fields (minute hour day-of-month month day-of-week)", ErrInvalidExpression)
	}
	wall, err := parser.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: a field is out of range or malformed", ErrInvalidExpression)
	}
	return &Schedule{expression: strings.Join(strings.Fields(trimmed), " "), wall: wall}, nil
}

// String returns the expression with single spaces between its fields; it
// parses to the same schedule.
func (s *Schedule) String() string { return s.expression }

// Next returns the first firing strictly after the instant after, evaluating
// the expression in zone, and false when the expression never fires again
// (for example "0 0 31 2 *").
func (s *Schedule) Next(after time.Time, zone *time.Location) (time.Time, bool) {
	cursor := wallClock(after.In(zone))
	for range maxWallScans {
		wall := s.wall.Next(cursor)
		if wall.IsZero() {
			return time.Time{}, false
		}
		if instant := ResolveWall(wall, zone); instant.After(after) {
			return instant, true
		}
		cursor = wall
	}
	return time.Time{}, false
}

// wallClock copies the date and time fields of t into a UTC time, so that
// the expression is evaluated without any daylight-saving jumps.
func wallClock(t time.Time) time.Time {
	year, month, day := t.Date()
	hour, minute, second := t.Clock()
	return time.Date(year, month, day, hour, minute, second, 0, time.UTC)
}

// ResolveWall returns the instant at which the wall clock of zone shows the
// date and time fields of wall (its own location is ignored). See the
// package comment for the two daylight-saving cases.
func ResolveWall(wall time.Time, zone *time.Location) time.Time {
	naive := wallClock(wall)
	_, offsetBefore := naive.Add(-24 * time.Hour).In(zone).Zone()
	_, offsetAfter := naive.Add(24 * time.Hour).In(zone).Zone()
	first, firstOK := atOffset(naive, offsetBefore, zone)
	second, secondOK := atOffset(naive, offsetAfter, zone)
	switch {
	case firstOK && secondOK:
		if second.Before(first) {
			return second
		}
		return first
	case firstOK:
		return first
	case secondOK:
		return second
	default: // the wall-clock time does not exist: keep the distance past the gap
		return naive.Add(-time.Duration(offsetBefore) * time.Second)
	}
}

// atOffset returns naive as an instant under a fixed offset (seconds east of
// UTC) when the zone's wall clock shows naive at that instant.
func atOffset(naive time.Time, offsetSeconds int, zone *time.Location) (time.Time, bool) {
	instant := naive.Add(-time.Duration(offsetSeconds) * time.Second)
	return instant, wallClock(instant.In(zone)).Equal(naive)
}

// LoadZone returns the IANA zone called name. "Local" and the empty name are
// refused: a schedule must mean the same thing on every machine.
func LoadZone(name string) (*time.Location, error) {
	switch {
	case name == "" || name == "Local" || len(name) > MaxZoneNameLength:
		return nil, fmt.Errorf("%w: use an IANA name such as Europe/Berlin", ErrInvalidZone)
	case strings.ContainsAny(name, " \t\r\n\\") || strings.Contains(name, ".."):
		return nil, fmt.Errorf("%w: use an IANA name such as Europe/Berlin", ErrInvalidZone)
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown zone", ErrInvalidZone)
	}
	return zone, nil
}
