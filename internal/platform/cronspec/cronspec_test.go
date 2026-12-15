package cronspec_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/cronspec"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	zone, err := cronspec.LoadZone(name)
	require.NoError(t, err)
	return zone
}

func mustParse(t *testing.T, expression string) *cronspec.Schedule {
	t.Helper()
	schedule, err := cronspec.Parse(expression)
	require.NoError(t, err)
	return schedule
}

func utc(value string) time.Time {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func TestSchedule_nextFollowsTheWallClockAcrossDaylightSaving(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		expression string
		zone       string
		after      string
		want       []string // the next firings, one after the other
	}{
		{
			name: "a daily time inside the missing hour fires once, after the gap", expression: "30 2 * * *", zone: "America/New_York",
			after: "2026-03-07T12:00:00Z", want: []string{"2026-03-08T07:30:00Z", "2026-03-09T06:30:00Z"},
		},
		{
			name: "a daily time inside the repeated hour fires at its first occurrence only", expression: "30 1 * * *", zone: "America/New_York",
			after: "2026-10-31T12:00:00Z", want: []string{"2026-11-01T05:30:00Z", "2026-11-02T06:30:00Z"},
		},
		{
			name: "an hourly schedule never fires twice for the hour after the gap", expression: "0 * * * *", zone: "America/New_York",
			after: "2026-03-08T06:30:00Z", want: []string{"2026-03-08T07:00:00Z", "2026-03-08T08:00:00Z"},
		},
		{
			name: "a firing after the second occurrence of the repeated hour waits for the next wall-clock time", expression: "*/30 * * * *", zone: "America/New_York",
			after: "2026-11-01T06:10:00Z", want: []string{"2026-11-01T07:00:00Z"},
		},
		{
			name: "Europe clocks go forward on a different date than the United States", expression: "30 2 * * *", zone: "Europe/Berlin",
			after: "2026-03-28T12:00:00Z", want: []string{"2026-03-29T01:30:00Z", "2026-03-30T00:30:00Z"},
		},
		{
			name: "a half-hour daylight-saving step moves the time by the gap", expression: "15 2 * * *", zone: "Australia/Lord_Howe",
			after: "2026-10-03T00:00:00Z", want: []string{"2026-10-03T15:45:00Z"},
		},
		{
			name: "a zone without daylight saving is a fixed offset", expression: "0 9 * * 1", zone: "Asia/Kolkata",
			after: "2026-12-14T04:00:00Z", want: []string{"2026-12-21T03:30:00Z"},
		},
		{
			name: "the day of the month is the local one near the date line", expression: "0 0 1 * *", zone: "Pacific/Kiritimati",
			after: "2026-12-01T00:00:00Z", want: []string{"2026-12-31T10:00:00Z"},
		},
		{
			name: "UTC is the zone of an empty offset", expression: "5 4 * * *", zone: "UTC",
			after: "2026-12-15T04:05:00Z", want: []string{"2026-12-16T04:05:00Z"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			schedule, zone := mustParse(t, tc.expression), mustZone(t, tc.zone)
			cursor := utc(tc.after)

			for _, want := range tc.want {
				got, ok := schedule.Next(cursor, zone)

				require.True(t, ok, "expression %q fires again", tc.expression)
				assert.Equal(t, want, got.UTC().Format(time.RFC3339), "firing after %s", cursor.Format(time.RFC3339))
				cursor = got
			}
		})
	}
}

func TestSchedule_nextIsStrictlyAfterItsArgument(t *testing.T) {
	t.Parallel()
	schedule, zone := mustParse(t, "0 12 * * *"), mustZone(t, "Europe/Berlin")
	noon := utc("2026-12-15T11:00:00Z")

	got, ok := schedule.Next(noon, zone)

	require.True(t, ok)
	assert.Equal(t, utc("2026-12-16T11:00:00Z"), got, "a firing at the argument itself is not returned")
}

func TestSchedule_nextReportsAnExpressionThatNeverFires(t *testing.T) {
	t.Parallel()
	schedule := mustParse(t, "0 0 31 2 *")

	_, ok := schedule.Next(utc("2026-12-15T00:00:00Z"), time.UTC)

	assert.False(t, ok, "31 February does not exist")
}

func TestParse_refusesWhatIsNotFiveFields(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"empty":                  "",
		"blank":                  "   ",
		"four fields":            "* * * *",
		"six fields (seconds)":   "0 * * * * *",
		"a descriptor":           "@daily",
		"an interval descriptor": "@every 1m",
		"a zone prefix":          "TZ=Europe/Berlin 0 9 * * *",
		"a cron zone prefix":     "CRON_TZ=UTC 0 9 * * *",
		"minute out of range":    "60 * * * *",
		"hour out of range":      "0 24 * * *",
		"day of month zero":      "0 0 0 * *",
		"month thirteen":         "0 0 1 13 *",
		"a reversed range":       "0 9-5 * * *",
		"letters":                "a b c d e",
		"too long":               strings.Repeat("1,", cronspec.MaxExpressionLength) + "1 * * * *",
	}
	for name, expression := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := cronspec.Parse(expression)

			require.ErrorIs(t, err, cronspec.ErrInvalidExpression)
			if strings.TrimSpace(expression) != "" {
				assert.NotContains(t, err.Error(), expression, "an error never echoes the input")
			}
		})
	}
}

func TestParse_acceptsTheStandardForms(t *testing.T) {
	t.Parallel()
	for _, expression := range []string{"* * * * *", "*/15 9-17 * * 1-5", "0 0 1,15 * *", "30 6 * jan mon", "0 0 29 2 *", "  0   9  *  *  *  "} {
		_, err := cronspec.Parse(expression)

		require.NoError(t, err, expression)
	}
}

func TestParse_stringNormalizesWhitespace(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "0 9 * * 1", mustParse(t, "  0   9 *  * 1 ").String())
}

func TestLoadZone(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"UTC", "Europe/Berlin", "America/Argentina/Buenos_Aires", "Pacific/Kiritimati"} {
		zone, err := cronspec.LoadZone(name)

		require.NoError(t, err, name)
		assert.Equal(t, name, zone.String())
	}
	for name, input := range map[string]string{
		"empty": "", "Local": "Local", "unknown": "Mars/Olympus", "a path": "../etc/passwd", "a space": "Europe/ Berlin",
		"too long": strings.Repeat("a", cronspec.MaxZoneNameLength+1), "absolute": "/usr/share/zoneinfo/UTC",
	} {
		_, err := cronspec.LoadZone(input)

		require.ErrorIs(t, err, cronspec.ErrInvalidZone, name)
	}
}

func TestResolveWall(t *testing.T) {
	t.Parallel()
	newYork := mustZone(t, "America/New_York")
	cases := []struct {
		name string
		wall time.Time
		want string
	}{
		{"an ordinary time", time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC), "2026-07-04T13:00:00Z"},
		{"the first of two occurrences", time.Date(2026, 11, 1, 1, 30, 0, 0, time.UTC), "2026-11-01T05:30:00Z"},
		{"a time in the missing hour", time.Date(2026, 3, 8, 2, 30, 0, 0, time.UTC), "2026-03-08T07:30:00Z"},
		{"the first minute after the gap", time.Date(2026, 3, 8, 3, 0, 0, 0, time.UTC), "2026-03-08T07:00:00Z"},
		{"the location of the argument is ignored", time.Date(2026, 7, 4, 9, 0, 0, 0, mustZone(t, "Asia/Tokyo")), "2026-07-04T13:00:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := cronspec.ResolveWall(tc.wall, newYork)

			assert.Equal(t, tc.want, got.UTC().Format(time.RFC3339))
		})
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{"* * * * *", "0 9 * * 1", "*/5 1-3 1,2 jan-mar mon", "", "@daily", "60 * * * *", "0 0 31 2 *", strings.Repeat("9", 300)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, expression string) {
		schedule, err := cronspec.Parse(expression)
		if err != nil {
			require.ErrorIs(t, err, cronspec.ErrInvalidExpression)
			return
		}
		again, err := cronspec.Parse(schedule.String())
		require.NoError(t, err, "the normalized form of %q parses", expression)
		assert.Equal(t, schedule.String(), again.String(), "normalizing twice changes nothing")

		after := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		for _, zone := range []string{"UTC", "America/New_York", "Australia/Lord_Howe"} {
			next, ok := schedule.Next(after, mustZoneForFuzz(zone))
			if ok {
				assert.True(t, next.After(after), "the next firing of %q in %s is after its argument", expression, zone)
			}
		}
	})
}

func mustZoneForFuzz(name string) *time.Location {
	zone, err := cronspec.LoadZone(name)
	if err != nil {
		panic(err)
	}
	return zone
}
