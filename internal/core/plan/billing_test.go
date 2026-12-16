package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/plan"
)

// plansFile builds a plans file whose paid plans carry the given fragment.
func plansFile(paid, free string) string {
	limits := "    daily_sends: 10\n    mailboxes: 1\n    storage_bytes: 1\n    mcp_hourly_budget: 1\n    max_body_retention_days: 30\n"
	return "version: 1\ndefault_plan: free\nrestricted_plan: restricted\nplans:\n" +
		"  free:\n" + limits + free +
		"  restricted:\n" + limits +
		"  starter:\n" + limits + paid
}

func TestParseReadsPricesAndPaymentMethods(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(plansFile(
		"    stripe_prices:\n      monthly: price_StarterM1\n      yearly: price_StarterY1\n    stripe_usage_price: price_StarterU1\n    payment_methods: [card, sepa_debit]\n", "")))
	require.NoError(t, err)
	starter, err := catalog.Lookup("starter")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"monthly": "price_StarterM1", "yearly": "price_StarterY1"}, starter.Prices)
	assert.Equal(t, "price_StarterU1", starter.UsagePrice)
	assert.Equal(t, []string{"card", "sepa_debit"}, starter.PaymentMethods)
}

func TestParseRefusesBadBilling(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		paid, free string
		want       string
	}{
		"a price that is not a Stripe Price ID": {"    stripe_prices:\n      monthly: prod_123456\n", "", "not a Stripe Price ID"},
		"an unknown interval":                   {"    stripe_prices:\n      weekly: price_Abcdef1\n", "", "unknown interval"},
		"a usage price of the wrong shape":      {"    stripe_usage_price: nope\n", "", "stripe_usage_price"},
		"an unknown payment method":             {"    payment_methods: [check]\n", "", "unknown method"},
		"a payment method twice":                {"    payment_methods: [card, card]\n", "", "twice"},
		"a price on the free plan":              {"", "    stripe_prices:\n      monthly: price_Abcdef1\n", "not bought"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := plan.Parse([]byte(plansFile(tc.paid, tc.free)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("one price on two plans", func(t *testing.T) {
		t.Parallel()
		file := plansFile("    stripe_prices:\n      monthly: price_Shared1\n", "") +
			"  growth:\n    daily_sends: 20\n    mailboxes: 1\n    storage_bytes: 1\n    mcp_hourly_budget: 1\n    max_body_retention_days: 30\n" +
			"    stripe_prices:\n      monthly: price_Shared1\n"
		_, err := plan.Parse([]byte(file))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already belongs")
	})
}

func TestRequireStripePrices(t *testing.T) {
	t.Parallel()
	t.Run("the shipped catalog names no price yet, so Stripe cannot be turned on with it", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Default()
		require.NoError(t, err)
		err = catalog.RequireStripePrices()
		require.Error(t, err)
		for _, paid := range []string{"starter", "growth", "scale"} {
			assert.Contains(t, err.Error(), paid)
		}
		assert.NotContains(t, err.Error(), `"free"`)
		assert.NotContains(t, err.Error(), `"restricted"`)
	})

	t.Run("passes when every bought plan has a monthly price", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Parse([]byte(plansFile("    stripe_prices:\n      monthly: price_StarterM1\n", "")))
		require.NoError(t, err)
		require.NoError(t, catalog.RequireStripePrices())
	})

	t.Run("a yearly price alone is not enough", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Parse([]byte(plansFile("    stripe_prices:\n      yearly: price_StarterY1\n", "")))
		require.NoError(t, err)
		require.Error(t, catalog.RequireStripePrices())
	})
}

func TestPlanForPriceAndPurchasable(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(plansFile("    stripe_prices:\n      monthly: price_StarterM1\n      yearly: price_StarterY1\n    stripe_usage_price: price_StarterU1\n", "")))
	require.NoError(t, err)

	for priceID, want := range map[string]string{"price_StarterM1": "starter", "price_StarterY1": "starter", "price_StarterU1": "starter"} {
		got, ok := catalog.PlanForPrice(priceID)
		assert.True(t, ok, priceID)
		assert.Equal(t, want, got, priceID)
	}
	for _, unknown := range []string{"", "price_Unknown1", "starter"} {
		_, ok := catalog.PlanForPrice(unknown)
		assert.False(t, ok, "%q", unknown)
	}
	assert.True(t, catalog.Purchasable("starter"))
	assert.False(t, catalog.Purchasable("free"))
	assert.False(t, catalog.Purchasable("nope"))
}
