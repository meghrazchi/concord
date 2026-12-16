package stripe_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

const meterDetail = "meter concord_recipients_accepted"

func starterSpecs() []billing.PriceSpec {
	return []billing.PriceSpec{
		{Plan: "starter", ProductID: "concord_starter", ProductName: "Concord Starter", LookupKey: "concord_starter_monthly_v1", Interval: "monthly", AmountCents: 2900, Currency: "usd"},
		{Plan: "starter", ProductID: "concord_starter", ProductName: "Concord Starter", LookupKey: "concord_starter_yearly_v1", Interval: "yearly", AmountCents: 29000, Currency: "usd"},
		{Plan: "starter", ProductID: "concord_starter", ProductName: "Concord Starter", LookupKey: "concord_starter_usage_v1", Interval: "monthly", Metered: true, Currency: "usd"},
	}
}

func driftKinds(drift []billing.Drift) []string {
	kinds := make([]string, 0, len(drift))
	for _, entry := range drift {
		kinds = append(kinds, entry.Kind+": "+entry.Detail)
	}
	return kinds
}

func activeCount(fake *stripetest.Server) int {
	count := 0
	for _, price := range fake.Prices() { //nolint:gocritic // a test helper over a few prices
		if price.Active {
			count++
		}
	}
	return count
}

func TestSyncPrices_createsWhatAnEmptyAccountLacks(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)

	drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs(), false)

	require.NoError(t, err)
	assert.Equal(t, []string{
		"missing: " + meterDetail,
		"missing: product concord_starter",
		"missing: price concord_starter_monthly_v1 2900 usd cents",
		"missing: price concord_starter_yearly_v1 29000 usd cents",
		"missing: price concord_starter_usage_v1 0 usd cents",
	}, driftKinds(drift))
	assert.Equal(t, []stripetest.Product{{ID: "concord_starter", Name: "Concord Starter", PlanOf: "starter"}}, fake.Products())
	monthly, found := fake.ActivePrice("concord_starter_monthly_v1")
	require.True(t, found)
	assert.Equal(t, "month", monthly.Interval)
	assert.Equal(t, "licensed", monthly.UsageType)
	yearly, _ := fake.ActivePrice("concord_starter_yearly_v1")
	assert.Equal(t, "year", yearly.Interval)
	usage, _ := fake.ActivePrice("concord_starter_usage_v1")
	assert.Equal(t, "metered", usage.UsageType, "the usage price is metered")
	assert.NotEmpty(t, usage.MeterID, "and tied to the meter the sync created")
}

func TestSyncPrices_secondRunChangesNothing(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	driver := newDriver(t, fake)
	_, err := driver.SyncPrices(t.Context(), starterSpecs(), false)
	require.NoError(t, err)
	pricesAfterFirst := fake.Prices()

	drift, err := driver.SyncPrices(t.Context(), starterSpecs(), false)

	require.NoError(t, err)
	assert.Empty(t, drift)
	assert.Equal(t, pricesAfterFirst, fake.Prices(), "no price was created or archived")
}

func TestSyncPrices_nonMeteredSpecsNeedNoMeter(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)

	drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs()[:2], false)

	require.NoError(t, err)
	assert.NotContains(t, driftKinds(drift), "missing: "+meterDetail)
	for _, request := range fake.Requests() {
		assert.NotContains(t, request.Path, "/v1/billing/meters", "a plan without usage never touches meters")
	}
}

func TestSyncPrices_changedAmountMovesTheKeyAndArchivesTheOldPrice(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("concord_starter")
	old := fake.SeedPrice("concord_starter", "concord_starter_monthly_v1", 1900, "usd")
	specs := starterSpecs()[:1]

	drift, err := newDriver(t, fake).SyncPrices(t.Context(), specs, false)

	require.NoError(t, err)
	assert.Equal(t, []string{"changed: price concord_starter_monthly_v1: have 1900 usd cents, want 2900 usd cents"}, driftKinds(drift))
	current, found := fake.ActivePrice("concord_starter_monthly_v1")
	require.True(t, found)
	assert.Equal(t, int64(2900), current.UnitAmount)
	assert.NotEqual(t, old.ID, current.ID)
	assert.Equal(t, 1, activeCount(fake), "the old price is archived")
}

func TestSyncPrices_archivesStrayActivePrices(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("concord_starter")
	stray := fake.SeedPrice("concord_starter", "", 500, "usd")

	drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs()[:1], false)

	require.NoError(t, err)
	assert.Contains(t, driftKinds(drift), "changed: archive unused price "+stray.ID)
	for _, price := range fake.Prices() {
		if price.ID == stray.ID {
			assert.False(t, price.Active, "the stray price is archived")
		}
	}
	_, found := fake.ActivePrice("concord_starter_monthly_v1")
	assert.True(t, found)
}

func TestSyncPrices_dryRunReportsDriftAndChangesNothing(t *testing.T) {
	t.Parallel()
	t.Run("on an empty account", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)

		drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs(), true)

		require.NoError(t, err)
		assert.Len(t, drift, 5, "meter, product and three prices")
		assert.Empty(t, fake.Products())
		assert.Empty(t, fake.Prices())
		for _, request := range fake.Requests() {
			assert.Equal(t, http.MethodGet, request.Method, "a dry run only reads: %s", request.Path)
		}
	})

	t.Run("on an account with a changed price and a stray one", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.SeedProduct("concord_starter")
		fake.SeedPrice("concord_starter", "concord_starter_monthly_v1", 1900, "usd")
		fake.SeedPrice("concord_starter", "", 500, "usd")
		before := fake.Prices()

		drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs()[:1], true)

		require.NoError(t, err)
		assert.Len(t, drift, 2)
		assert.Equal(t, before, fake.Prices())
	})
}

func TestSyncPrices_aProviderErrorReturnsTheDriftSoFar(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		failPath  string
		specs     []billing.PriceSpec
		seed      func(*stripetest.Server)
		wantDrift []string
	}{
		{
			name:      "listing meters",
			failPath:  "/v1/billing/meters",
			specs:     starterSpecs(),
			wantDrift: []string{},
		},
		{
			name:      "looking up the product",
			failPath:  "/v1/products/concord_starter",
			seed:      func(fake *stripetest.Server) { fake.SeedProduct("concord_starter") },
			wantDrift: []string{},
		},
		{
			name:      "creating the product",
			failPath:  "/v1/products",
			wantDrift: []string{"missing: product concord_starter"},
		},
		{
			name:      "listing the product's prices",
			failPath:  "/v1/prices",
			seed:      func(fake *stripetest.Server) { fake.SeedProduct("concord_starter") },
			wantDrift: []string{},
		},
		{
			name:      "creating a price",
			failPath:  "/v1/prices",
			wantDrift: []string{"missing: product concord_starter", "missing: price concord_starter_monthly_v1 2900 usd cents"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := stripetest.New(t)
			if tt.seed != nil {
				tt.seed(fake)
			}
			fake.FailNext(tt.failPath, http.StatusBadRequest, 100)

			specs := tt.specs
			if specs == nil {
				specs = starterSpecs()[:1]
			}

			drift, err := newDriver(t, fake).SyncPrices(t.Context(), specs, false)

			require.Error(t, err)
			assert.Equal(t, tt.wantDrift, driftKinds(drift))
		})
	}
}

func TestSyncPrices_aFailedArchiveReturnsTheDriftSoFar(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("concord_starter")
	stray := fake.SeedPrice("concord_starter", "", 500, "usd")
	fake.FailNext("/v1/prices/"+stray.ID, http.StatusBadRequest, 100)

	drift, err := newDriver(t, fake).SyncPrices(t.Context(), starterSpecs()[:1], false)

	require.Error(t, err)
	assert.Len(t, drift, 2, "the price to create and the one to archive were reported")
}

func TestSyncPrices_refusesAnUnknownInterval(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	specs := starterSpecs()[:1]
	specs[0].Interval = "weekly"

	_, err := newDriver(t, fake).SyncPrices(t.Context(), specs, false)

	require.ErrorContains(t, err, `unknown billing interval "weekly"`)
}

func TestSyncPrices_forgetsCachedPricesSoTheNextCheckoutSeesTheNewOne(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("concord_starter")
	fake.SeedPrice("concord_starter", "concord_starter_monthly_v1", 1900, "usd")
	driver := newDriver(t, fake)
	syncStarter(t, driver, "card")
	request := billing.CheckoutRequest{
		CustomerRef: "cus_1", Plan: "starter", PriceKey: "concord_starter_monthly_v1",
		SuccessURL: "https://app.example/ok", CancelURL: "https://app.example/no",
	}
	_, err := driver.CreateCheckoutURL(t.Context(), request)
	require.NoError(t, err)

	_, err = driver.SyncPrices(t.Context(), starterSpecs()[:1], false)
	require.NoError(t, err)
	_, err = driver.CreateCheckoutURL(t.Context(), request)
	require.NoError(t, err)

	current, _ := fake.ActivePrice("concord_starter_monthly_v1")
	requests := fake.Requests()
	assert.Equal(t, []string{current.ID}, requests[len(requests)-1].Form["line_items[0][price]"])
}
