// Package testtiming keeps wall-clock assertions in tests meaningful.
//
// A CPU budget such as "linting a 50 KiB message takes under 50 ms" holds on
// an unloaded machine without instrumentation. Under the race detector code
// runs 2 to 20 times slower, so the same assertion fails by chance there,
// and CI runs every test with -race. Scale widens such a budget under the
// race detector: a gross regression (an accidental quadratic loop) still
// fails, run-to-run noise does not. Budget skips the test where no budget
// is meaningful at all (-short, or a machine marked as loaded).
//
// scripts/check-timing-budgets.sh fails on a sub-second wall-clock
// assertion in a test that neither uses Scale nor states why its bound is
// independent of CPU speed (a "// timing:" comment on the line).
package testtiming

import (
	"os"
	"testing"
	"time"
)

// SkipEnv, set to any value, skips every timing budget (a loaded machine).
const SkipEnv = "CONCORD_SKIP_TIMING_BUDGETS"

// RaceFactor is how much Scale widens a budget under the race detector.
const RaceFactor = 10

// TB is the part of testing.TB that Budget uses.
type TB interface {
	Helper()
	Skip(args ...any)
}

var _ TB = testing.TB(nil)

// Budget skips the calling test where no timing is meaningful: with -short,
// or when SkipEnv is set.
func Budget(t TB) {
	t.Helper()
	switch {
	case testing.Short():
		t.Skip("timing budget: skipped with -short")
	case os.Getenv(SkipEnv) != "":
		t.Skip("timing budget: skipped by " + SkipEnv)
	}
}

// Scale returns the CPU budget d for this build: d, or RaceFactor times d
// under the race detector.
func Scale(d time.Duration) time.Duration {
	if RaceEnabled {
		return d * RaceFactor
	}
	return d
}
