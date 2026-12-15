// Package billingtest is the contract suite every billing.Provider driver
// passes (architecture skill: a driver is done when it passes the suite).
package billingtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
)

// Run runs the contract against a provider and returns nothing; reported
// reads back the keys the driver holds so the suite can prove idempotency.
func Run(t *testing.T, provider billing.Provider, reported func() []string) {
	t.Helper()
	ctx := context.Background()

	t.Run("sync customer is stable", func(t *testing.T) {
		first, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme"})
		require.NoError(t, err)
		again, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_a", DisplayName: "Acme Inc"})
		require.NoError(t, err)
		assert.NotEmpty(t, first)
		assert.Equal(t, first, again)
		other, err := provider.SyncCustomer(ctx, billing.Customer{OrgID: "org_b", DisplayName: "Globex"})
		require.NoError(t, err)
		assert.NotEqual(t, first, other)
	})

	t.Run("report usage is idempotent on the key", func(t *testing.T) {
		record := billing.UsageRecord{
			IdempotencyKey: "org_a:2026-12-01:recipients_accepted:r1", CustomerRef: "cus_1",
			Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Metric: billing.MetricRecipientsAccepted, Quantity: 40, Revision: 1,
		}
		require.NoError(t, provider.ReportUsage(ctx, record))
		require.NoError(t, provider.ReportUsage(ctx, record))
		count := 0
		for _, key := range reported() {
			if key == record.IdempotencyKey {
				count++
			}
		}
		assert.Equal(t, 1, count)
	})

	t.Run("report usage refuses an invalid record", func(t *testing.T) {
		for name, record := range map[string]billing.UsageRecord{
			"no key":      {CustomerRef: "c", Day: time.Now(), Metric: "m", Quantity: 1, Revision: 1},
			"no customer": {IdempotencyKey: "k", Day: time.Now(), Metric: "m", Quantity: 1, Revision: 1},
			"zero":        {IdempotencyKey: "k", CustomerRef: "c", Day: time.Now(), Metric: "m", Revision: 1},
			"no revision": {IdempotencyKey: "k", CustomerRef: "c", Day: time.Now(), Metric: "m", Quantity: 1},
			"no day":      {IdempotencyKey: "k", CustomerRef: "c", Metric: "m", Quantity: 1, Revision: 1},
		} {
			assert.Error(t, provider.ReportUsage(ctx, record), name)
		}
	})
}
