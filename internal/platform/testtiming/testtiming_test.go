package testtiming_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/platform/testtiming"
)

type recorder struct{ skipped []any }

func (r *recorder) Helper()          {}
func (r *recorder) Skip(args ...any) { r.skipped = args }

func TestBudget(t *testing.T) {
	r := &recorder{}
	t.Setenv(testtiming.SkipEnv, "")
	testtiming.Budget(r)
	assert.Equal(t, testing.Short(), r.skipped != nil, "skips only in short runs")

	r = &recorder{}
	t.Setenv(testtiming.SkipEnv, "1")
	testtiming.Budget(r)
	assert.NotNil(t, r.skipped, "the environment variable skips every budget")
}

func TestScale(t *testing.T) {
	t.Parallel()
	want := 50 * time.Millisecond
	if testtiming.RaceEnabled {
		want *= testtiming.RaceFactor
	}
	assert.Equal(t, want, testtiming.Scale(50*time.Millisecond))
}
