package schedulelock_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedulelock"
)

func TestCheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		key, owner string
		ttl        time.Duration
		valid      bool
	}{
		{"a schedule ID and a run", "sch_01ABC", "run-1.2", time.Second, true},
		{"the longest ttl", "k", "o", schedulelock.MaxTTL, true},
		{"a ttl over the limit", "k", "o", schedulelock.MaxTTL + time.Nanosecond, false},
		{"a negative ttl", "k", "o", -time.Second, false},
		{"the longest key", strings.Repeat("k", 128), "o", time.Second, true},
		{"a key one too long", strings.Repeat("k", 129), "o", time.Second, false},
		{"a key with a colon", "a:b", "o", time.Second, false},
		{"a key with a newline", "a\nb", "o", time.Second, false},
		{"an owner with a space", "k", "o 1", time.Second, false},
		{"an empty owner", "k", "", time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := schedulelock.Check(tc.key, tc.owner, tc.ttl)

			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}
