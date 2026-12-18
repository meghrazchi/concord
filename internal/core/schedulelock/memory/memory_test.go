package memory_test

import (
	"testing"
	"time"

	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/schedulelock/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunScheduleLockerSuite(t, func(t *testing.T) (ports.ScheduleLocker, ports.ScheduleLocker, func(time.Duration)) {
		t.Helper()
		clk := clock.NewManual(time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
		shared := memory.New(clk)
		return shared, shared, func(d time.Duration) { clk.Advance(d) }
	})
}
