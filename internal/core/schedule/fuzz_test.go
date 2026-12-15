package schedule_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/schedule"
)

// FuzzCreateInput feeds arbitrary cron expressions, zones, local times and
// recipients to Create: it must refuse or accept, never panic, and anything
// it accepts must be claimable at its first due time.
func FuzzCreateInput(f *testing.F) {
	f.Add("0 9 * * *", "Europe/Berlin", "ada@example.org", "Asia/Tokyo", int64(0))
	f.Add("*/5 * 29 2 1", "UTC", "a@b.co", "", int64(86400))
	f.Add("", "", "", "", int64(-1))
	f.Add("0 0 31 2 *", "../etc", "x", "Local", int64(1<<40))
	f.Fuzz(func(t *testing.T, expr, zone, address, recipientZone string, offsetSeconds int64) {
		env := newFixture(t)
		payload := payloadTo(address)
		payload.Recipients[0].Timezone = recipientZone
		localTime := start.Add(time.Duration(offsetSeconds%(400*86400)) * time.Second)
		for _, kind := range []model.ScheduleKind{model.ScheduleOneOff, model.ScheduleCron, model.ScheduleRecipientTZ} {
			created, err := env.svc.Create(t.Context(), ownerA(), schedule.CreateInput{
				DomainID: string(domainA), Kind: kind, RunAt: localTime, CronExpr: expr, LocalRunAt: localTime, Timezone: zone, Payload: payload,
			})
			if err != nil {
				continue
			}
			require.False(t, created.NextRunAt.IsZero())
			require.NoError(t, model.CheckSchedule(created.OrgID, &created, nil), "kind %s", kind)
		}
	})
}
