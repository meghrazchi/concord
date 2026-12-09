package porttest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// day0 is the UTC day of base.
var day0 = model.UTCDay(base)

// meterAll runs MeterUsage until a pass meters nothing and returns the sum.
func meterAll(ctx context.Context, t *testing.T, s ports.UsageStore, limit int) model.MeterResult {
	t.Helper()
	var sum model.MeterResult
	for range 1000 {
		r, err := s.MeterUsage(ctx, at(100), limit)
		require.NoError(t, err)
		if r == (model.MeterResult{}) {
			return sum
		}
		sum.Messages += r.Messages
		sum.Events += r.Events
	}
	require.FailNow(t, "metering did not terminate")
	return sum
}

// usageFixture stores, for one organization, a transactional message with
// four intake events and two delivery events on day0 and a delivered event
// on the next day, and a marketing message with one intake event.
type usageFixture struct {
	org     model.Organization
	tx, mkt model.Message
}

func newUsageFixture(t *testing.T, stores ports.Stores) usageFixture {
	t.Helper()
	ctx := t.Context()
	org := newOrg(t, stores)
	tx := newMessage(t, org.ID)
	mkt := newMessage(t, org.ID)
	mkt.Stream, mkt.SizeBytes, mkt.CreatedAt = model.StreamMarketing, 100, at(5)
	require.NoError(t, stores.Messages.CreateMessage(ctx, org.ID, tx))
	require.NoError(t, stores.Messages.CreateMessage(ctx, org.ID, mkt))
	nextDay := newEvent(t, tx, model.EventDelivered, "bob@example.org", 0)
	nextDay.OccurredAt = base.Add(24 * time.Hour)
	require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{
		newEvent(t, tx, model.EventQueued, "ana@example.org", 1),
		newEvent(t, tx, model.EventQueued, "bob@example.org", 1),
		newEvent(t, tx, model.EventRejected, "eve@example.org", 1),
		newEvent(t, tx, model.EventSuppressed, "sam@example.org", 1),
		newEvent(t, tx, model.EventSent, "ana@example.org", 2),
		newEvent(t, tx, model.EventBounced, "ana@example.org", 3),
		newEvent(t, tx, model.EventOpened, "bob@example.org", 4),
		nextDay,
		newEvent(t, mkt, model.EventQueued, "ana@example.org", 6),
	}))
	return usageFixture{org: org, tx: tx, mkt: mkt}
}

// wantUsage is the usage of a fully metered usageFixture.
func (f usageFixture) wantUsage() []model.UsageDay {
	return []model.UsageDay{
		{OrgID: f.org.ID, Day: day0, Stream: model.StreamMarketing, Counters: model.UsageCounters{
			Messages: 1, Accepted: 1, SizeBytes: 100,
		}},
		{OrgID: f.org.ID, Day: day0, Stream: model.StreamTransactional, Counters: model.UsageCounters{
			Messages: 1, Accepted: 2, Rejected: 1, Suppressed: 1, SizeBytes: 2048, Sent: 1, Bounced: 1,
		}},
		{OrgID: f.org.ID, Day: day0.Add(24 * time.Hour), Stream: model.StreamTransactional, Counters: model.UsageCounters{
			Delivered: 1,
		}},
	}
}

// fixtureEvents is the number of events a usageFixture stores.
const fixtureEvents = 9

func usageRange(from, to time.Time, stream model.Stream) model.UsageFilter {
	return model.UsageFilter{From: from, To: to, Stream: stream}
}

func assertUsage(t *testing.T, want, got []model.UsageDay) {
	t.Helper()
	require.Len(t, got, len(want))
	for i := range want {
		assert.Equal(t, want[i].OrgID, got[i].OrgID, "row %d", i)
		sameTime(t, want[i].Day, got[i].Day, "row %d", i)
		assert.Equal(t, want[i].Stream, got[i].Stream, "row %d", i)
		assert.Equal(t, want[i].Counters, got[i].Counters, "row %d", i)
	}
}

// RunUsageStoreSuite exercises a ports.UsageStore: exactly-once metering
// across passes, batches, concurrent callers and transactions, the read
// side's filters, and tenant isolation.
func RunUsageStoreSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	newStores := func(t *testing.T) ports.Stores {
		t.Helper()
		s, _ := newDriver(t)
		return s
	}
	usageMeterCases(t, newStores)
	usageListCases(t, newStores)
	usageTxCases(t, newDriver)
}

func usageMeterCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("MeterCountsEveryRowOnce", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		f := newUsageFixture(t, s)
		got := meterAll(ctx, t, s.Usage, 1000)
		assert.Equal(t, model.MeterResult{Messages: 2, Events: fixtureEvents}, got)
		assert.Equal(t, model.MeterResult{}, meterAll(ctx, t, s.Usage, 1000), "a second pass meters nothing")
		rows, err := s.Usage.ListUsage(ctx, f.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, f.wantUsage(), rows)
	})

	t.Run("MeterInBatches", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		f := newUsageFixture(t, s)
		r, err := s.Usage.MeterUsage(ctx, at(100), 1)
		require.NoError(t, err)
		assert.Equal(t, model.MeterResult{Messages: 1, Events: 1}, r, "limit bounds messages and events each")
		rest := meterAll(ctx, t, s.Usage, 2)
		assert.Equal(t, model.MeterResult{Messages: 1, Events: fixtureEvents - 1}, rest)
		rows, err := s.Usage.ListUsage(ctx, f.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, f.wantUsage(), rows)
	})

	t.Run("LaterEventsAddToTheDay", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s := newStores(t)
		f := newUsageFixture(t, s)
		meterAll(ctx, t, s.Usage, 1000)
		require.NoError(t, s.Messages.AppendEvents(ctx, f.org.ID, []model.Event{
			newEvent(t, f.tx, model.EventComplained, "bob@example.org", 50),
			newEvent(t, f.tx, model.EventDeferred, "ana@example.org", 51),
		}))
		assert.Equal(t, model.MeterResult{Events: 2}, meterAll(ctx, t, s.Usage, 1000))
		rows, err := s.Usage.ListUsage(ctx, f.org.ID, usageRange(day0, day0, model.StreamTransactional))
		require.NoError(t, err)
		want := f.wantUsage()[1]
		want.Counters.Complained, want.Counters.Deferred = 1, 1
		assertUsage(t, []model.UsageDay{want}, rows)
	})

	t.Run("ConcurrentMeteringCountsOnce", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		fixture := newUsageFixture(t, stores)
		results := race(raceCount, func(int) error {
			for range 20 {
				r, err := stores.Usage.MeterUsage(ctx, at(100), 1)
				if err != nil || r == (model.MeterResult{}) {
					return wrap("meter", err)
				}
			}
			return nil
		})
		require.NoError(t, errors.Join(results...))
		meterAll(ctx, t, stores.Usage, 1000)
		rows, err := stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, fixture.wantUsage(), rows)
	})

	t.Run("SandboxTrafficIsNotMetered", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		fixture := newUsageFixture(t, stores)
		cred := newCredential(t, fixture.org.ID, 0)
		cred.Kind = model.CredentialTest
		require.NoError(t, stores.Credentials.CreateCredential(ctx, fixture.org.ID, cred))
		sb := newMessage(t, fixture.org.ID)
		sb.CredentialID = cred.ID
		require.NoError(t, stores.Messages.CreateMessage(ctx, fixture.org.ID, sb))
		require.NoError(t, stores.Messages.AppendEvents(ctx, fixture.org.ID, []model.Event{
			newEvent(t, sb, model.EventQueued, "bounce@sandbox.concord.dev", 1),
			newEvent(t, sb, model.EventBounced, "bounce@sandbox.concord.dev", 2),
			newEvent(t, sb, model.EventComplained, "complaint@sandbox.concord.dev", 3),
		}))
		got := meterAll(ctx, t, stores.Usage, 1000)
		assert.Equal(t, model.MeterResult{Messages: 3, Events: fixtureEvents + 3}, got,
			"sandbox rows are metered (stamped) like every other row")
		assert.Equal(t, model.MeterResult{}, meterAll(ctx, t, stores.Usage, 1000), "a second pass meters nothing")
		rows, err := stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, fixture.wantUsage(), rows)
	})

	t.Run("ConcurrentMeteringAcrossTenants", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		fixtures := make([]usageFixture, 4)
		for i := range fixtures {
			fixtures[i] = newUsageFixture(t, stores)
		}
		// Small batches from many callers overlap on usage keys of several
		// tenants in different orders: no pass may fail (deadlock) and none
		// may count a row twice.
		results := race(raceCount, func(int) error {
			for range 20 {
				r, err := stores.Usage.MeterUsage(ctx, at(100), 3)
				if err != nil || r == (model.MeterResult{}) {
					return wrap("meter", err)
				}
			}
			return nil
		})
		require.NoError(t, errors.Join(results...))
		meterAll(ctx, t, stores.Usage, 1000)
		for i := range fixtures {
			f := &fixtures[i]
			rows, err := stores.Usage.ListUsage(ctx, f.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
			require.NoError(t, err)
			assertUsage(t, f.wantUsage(), rows)
		}
	})

	t.Run("MeterArguments", func(t *testing.T) {
		t.Parallel()
		s := newStores(t)
		_, err := s.Usage.MeterUsage(t.Context(), at(1), 0)
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = s.Usage.MeterUsage(t.Context(), time.Time{}, 10)
		require.ErrorIs(t, err, model.ErrInvalid)
		r, err := s.Usage.MeterUsage(t.Context(), at(1), ports.MaxMeterBatch+1)
		require.NoError(t, err, "a limit above the cap is clamped")
		assert.Equal(t, model.MeterResult{}, r)
	})
}

func usageListCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("ListFilters", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		fixture := newUsageFixture(t, stores)
		meterAll(ctx, t, stores.Usage, 1000)
		want := fixture.wantUsage()

		rows, err := stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0, model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, want[:2], rows)

		rows, err = stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamTransactional))
		require.NoError(t, err)
		assertUsage(t, []model.UsageDay{want[1], want[2]}, rows)

		rows, err = stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0.Add(48*time.Hour), day0.Add(72*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assert.NotNil(t, rows, "an empty result is an empty slice")
		assert.Empty(t, rows)
	})

	t.Run("ListIsTenantScoped", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores := newStores(t)
		a := newUsageFixture(t, stores)
		b := newUsageFixture(t, stores)
		meterAll(ctx, t, stores.Usage, 1000)
		all := usageRange(day0, day0.Add(24*time.Hour), model.StreamAll)
		rows, err := stores.Usage.ListUsage(ctx, a.org.ID, all)
		require.NoError(t, err)
		assertUsage(t, a.wantUsage(), rows)
		rows, err = stores.Usage.ListUsage(ctx, b.org.ID, all)
		require.NoError(t, err)
		assertUsage(t, b.wantUsage(), rows)
		rows, err = stores.Usage.ListUsage(ctx, missingOrg(t), all)
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("ListArguments", func(t *testing.T) {
		t.Parallel()
		stores := newStores(t)
		org := newOrg(t, stores)
		for name, f := range map[string]model.UsageFilter{
			"zero from":      usageRange(time.Time{}, day0, model.StreamAll),
			"not midnight":   usageRange(day0.Add(time.Hour), day0.Add(48*time.Hour), model.StreamAll),
			"not UTC":        usageRange(day0, day0.In(time.FixedZone("x", 3600)), model.StreamAll),
			"reversed":       usageRange(day0.Add(24*time.Hour), day0, model.StreamAll),
			"too long":       usageRange(day0, day0.Add(model.MaxUsageDays*24*time.Hour), model.StreamAll),
			"unknown stream": usageRange(day0, day0, model.Stream("inbound")),
		} {
			_, err := stores.Usage.ListUsage(t.Context(), org.ID, f)
			require.ErrorIs(t, err, model.ErrInvalid, name)
		}
		_, err := stores.Usage.ListUsage(t.Context(), org.ID, usageRange(day0, day0.Add((model.MaxUsageDays-1)*24*time.Hour), model.StreamAll))
		require.NoError(t, err, "the longest range")
	})
}

func usageTxCases(t *testing.T, newDriver TxFactory) {
	t.Helper()
	t.Run("MeterInTenantTxMetersOneTenant", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores, tx := newDriver(t)
		a := newUsageFixture(t, stores)
		b := newUsageFixture(t, stores)
		var got model.MeterResult
		require.NoError(t, tx.InTenantTx(ctx, a.org.ID, func(ctx context.Context, tx ports.Stores) error {
			var err error
			got, err = tx.Usage.MeterUsage(ctx, at(100), 1000)
			return wrap("meter", err)
		}))
		assert.Equal(t, model.MeterResult{Messages: 2, Events: fixtureEvents}, got)
		rows, err := stores.Usage.ListUsage(ctx, b.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assert.Empty(t, rows, "the other tenant is not metered")
		assert.Equal(t, model.MeterResult{Messages: 2, Events: fixtureEvents}, meterAll(ctx, t, stores.Usage, 1000))
	})

	t.Run("RolledBackMeteringIsRedone", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		stores, tx := newDriver(t)
		fixture := newUsageFixture(t, stores)
		err := tx.InTenantTx(ctx, fixture.org.ID, func(ctx context.Context, tx ports.Stores) error {
			if _, err := tx.Usage.MeterUsage(ctx, at(100), 1000); err != nil {
				return wrap("meter", err)
			}
			return errAbort
		})
		require.ErrorIs(t, err, errAbort)
		rows, err := stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assert.Empty(t, rows, "nothing was counted")
		assert.Equal(t, model.MeterResult{Messages: 2, Events: fixtureEvents}, meterAll(ctx, t, stores.Usage, 1000))
		rows, err = stores.Usage.ListUsage(ctx, fixture.org.ID, usageRange(day0, day0.Add(24*time.Hour), model.StreamAll))
		require.NoError(t, err)
		assertUsage(t, fixture.wantUsage(), rows)
	})

	t.Run("ListInTenantTxOfAnotherTenant", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		s, tx := newDriver(t)
		a := newOrg(t, s)
		b := newOrg(t, s)
		require.NoError(t, tx.InTenantTx(ctx, a.ID, func(ctx context.Context, tx ports.Stores) error {
			_, err := tx.Usage.ListUsage(ctx, b.ID, usageRange(day0, day0, model.StreamAll))
			assert.ErrorIs(t, err, model.ErrNotFound)
			return nil
		}))
	})
}
