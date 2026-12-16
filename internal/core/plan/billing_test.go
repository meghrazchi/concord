package plan_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/plan"
)

// plansFile builds a plans file whose paid plans carry the given fragment.
func plansFile(paid string) string { return plansFileWith("", paid, "") }

// plansFileWith adds top-level keys (currency, price_version).
func plansFileWith(top, paid, free string) string {
	limits := "    daily_sends: 10\n    mailboxes: 1\n    storage_bytes: 1\n    mcp_hourly_budget: 1\n    max_body_retention_days: 30\n"
	return "version: 1\ndefault_plan: free\nrestricted_plan: restricted\n" + top + "plans:\n" +
		"  free:\n" + limits + free +
		"  restricted:\n" + limits +
		"  starter:\n" + limits + paid
}

func TestParseReadsPricesAndPaymentMethods(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(plansFile(
		"    prices_cents: {monthly: 2900, yearly: 29000}\n    metered_usage: true\n    payment_methods: [card, sepa_debit]\n")))
	require.NoError(t, err)
	starter, err := catalog.Lookup("starter")
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"monthly": 2900, "yearly": 29000}, starter.PricesCents)
	assert.True(t, starter.MeteredUsage)
	assert.Equal(t, []string{"card", "sepa_debit"}, starter.PaymentMethods)
	assert.Equal(t, "usd", catalog.Currency(), "usd unless the file says otherwise")
}

func TestParseRefusesBadBilling(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		top, paid, free string
		want            string
	}{
		"an unknown interval":                {"", "    prices_cents: {weekly: 100}\n", "", "unknown interval"},
		"a zero amount":                      {"", "    prices_cents: {monthly: 0}\n", "", "must be between"},
		"a negative amount":                  {"", "    prices_cents: {monthly: -5}\n", "", "must be between"},
		"an amount above Stripe's largest":   {"", "    prices_cents: {monthly: 100000000}\n", "", "must be between"},
		"metered usage without a price":      {"", "    metered_usage: true\n", "", "needs prices_cents"},
		"an unknown payment method":          {"", "    payment_methods: [check]\n", "", "unknown method"},
		"a payment method twice":             {"", "    payment_methods: [card, card]\n", "", "twice"},
		"a price on the free plan":           {"", "", "    prices_cents: {monthly: 100}\n", "not bought"},
		"metered usage on the free plan":     {"", "", "    metered_usage: true\n", "needs prices_cents"},
		"a currency that is not a code":      {"currency: US-Dollar\n", "", "", "ISO 4217"},
		"a price version of zero or less":    {"price_version: -1\n", "", "", "price_version"},
		"a price version too long for a key": {"price_version: 1000\n", "", "", "price_version"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := plan.Parse([]byte(plansFileWith(tc.top, tc.paid, tc.free)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("a priced plan whose name cannot be part of a lookup key", func(t *testing.T) {
		t.Parallel()
		file := plansFile("") + "  Big_Plan:\n    daily_sends: 20\n    mailboxes: 1\n    storage_bytes: 1\n    mcp_hourly_budget: 1\n    max_body_retention_days: 30\n    prices_cents: {monthly: 100}\n"
		_, err := plan.Parse([]byte(file))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "lookup key")
	})
}

func TestLookupKeysAndProducts(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(plansFileWith("currency: eur\nprice_version: 3\n",
		"    prices_cents: {monthly: 2900, yearly: 29000}\n    metered_usage: true\n", "")))
	require.NoError(t, err)

	assert.Equal(t, "eur", catalog.Currency())
	for kind, want := range map[string]string{
		plan.IntervalMonthly: "concord_starter_monthly_v3", plan.IntervalYearly: "concord_starter_yearly_v3", plan.UsagePriceKind: "concord_starter_usage_v3",
	} {
		key := catalog.PriceLookupKey("starter", kind)
		assert.Equal(t, want, key)
		assert.Regexp(t, plan.LookupKeyPattern, key)
	}
	assert.Equal(t, "concord_starter", plan.ProductID("starter"))
}

func TestRequireStripePrices(t *testing.T) {
	t.Parallel()
	t.Run("the shipped catalog prices every plan that is sold", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Default()
		require.NoError(t, err)
		require.NoError(t, catalog.RequireStripePrices())
		for name, want := range map[string]map[string]int64{
			"starter": {"monthly": 2900, "yearly": 29000},
			"growth":  {"monthly": 14900, "yearly": 149000},
			"scale":   {"monthly": 69900, "yearly": 699000},
			"free":    nil, "restricted": nil,
		} {
			found, lookupErr := catalog.Lookup(name)
			require.NoError(t, lookupErr)
			assert.Equal(t, want, found.PricesCents, name)
			assert.Equal(t, want != nil, found.MeteredUsage, name)
		}
		assert.Equal(t, "usd", catalog.Currency())
	})

	t.Run("fails for a bought plan without a monthly price", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Parse([]byte(plansFile("")))
		require.NoError(t, err)
		err = catalog.RequireStripePrices()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "starter")
		assert.NotContains(t, err.Error(), `"free"`)
		assert.NotContains(t, err.Error(), `"restricted"`)
	})

	t.Run("passes when every bought plan has a monthly price", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Parse([]byte(plansFile("    prices_cents: {monthly: 2900}\n")))
		require.NoError(t, err)
		require.NoError(t, catalog.RequireStripePrices())
	})

	t.Run("a yearly price alone is not enough", func(t *testing.T) {
		t.Parallel()
		catalog, err := plan.Parse([]byte(plansFile("    prices_cents: {yearly: 29000}\n")))
		require.NoError(t, err)
		require.Error(t, catalog.RequireStripePrices())
	})
}

func TestPlanForProductAndPurchasable(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(plansFile("    prices_cents: {monthly: 2900}\n")))
	require.NoError(t, err)

	got, ok := catalog.PlanForProduct("concord_starter")
	assert.True(t, ok)
	assert.Equal(t, "starter", got)
	for _, unknown := range []string{"", "starter", "concord_nope", "concord_free", "prod_123"} {
		_, ok := catalog.PlanForProduct(unknown)
		assert.False(t, ok, "%q", unknown)
	}
	assert.True(t, catalog.Purchasable("starter"))
	assert.False(t, catalog.Purchasable("free"))
	assert.False(t, catalog.Purchasable("nope"))
}
