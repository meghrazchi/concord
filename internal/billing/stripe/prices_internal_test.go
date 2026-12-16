package stripe

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

func newPriceDriver(t *testing.T, fake *stripetest.Server, now func() time.Time) *Provider {
	t.Helper()
	driver, err := New(Config{APIKey: stripetest.APIKey, BaseURL: fake.URL, HTTPClient: fake.Client(), Now: now})
	require.NoError(t, err)
	return driver
}

func priceListRequests(fake *stripetest.Server) int {
	count := 0
	for _, request := range fake.Requests() {
		if request.Method == http.MethodGet && request.Path == "/v1/prices" {
			count++
		}
	}
	return count
}

func TestPriceIDs_cache(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("a second lookup inside the TTL is served from memory", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.SeedProduct("p")
		seeded := fake.SeedPrice("p", "key_a", 100, "usd")
		driver := newPriceDriver(t, fake, func() time.Time { return start })

		first, err := driver.priceIDs(t.Context(), "key_a")
		require.NoError(t, err)
		second, err := driver.priceIDs(t.Context(), "key_a")

		require.NoError(t, err)
		assert.Equal(t, map[string]string{"key_a": seeded.ID}, first)
		assert.Equal(t, first, second)
		assert.Equal(t, 1, priceListRequests(fake))
	})

	t.Run("an entry is fetched again once the TTL has passed", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.SeedProduct("p")
		fake.SeedPrice("p", "key_a", 100, "usd")
		now := start
		driver := newPriceDriver(t, fake, func() time.Time { return now })
		_, err := driver.priceIDs(t.Context(), "key_a")
		require.NoError(t, err)

		now = start.Add(DefaultPriceCacheTTL - time.Nanosecond)
		_, err = driver.priceIDs(t.Context(), "key_a")
		require.NoError(t, err)
		assert.Equal(t, 1, priceListRequests(fake), "just before expiry it is still cached")

		now = start.Add(DefaultPriceCacheTTL)
		_, err = driver.priceIDs(t.Context(), "key_a")
		require.NoError(t, err)
		assert.Equal(t, 2, priceListRequests(fake), "at expiry it is fetched again")
	})

	t.Run("forgetting drops the cached entries", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.SeedProduct("p")
		fake.SeedPrice("p", "key_a", 100, "usd")
		driver := newPriceDriver(t, fake, func() time.Time { return start })
		_, err := driver.priceIDs(t.Context(), "key_a")
		require.NoError(t, err)

		driver.forgetPrices()
		_, err = driver.priceIDs(t.Context(), "key_a")

		require.NoError(t, err)
		assert.Equal(t, 2, priceListRequests(fake))
	})
}

func TestPriceIDs_chunksKeysByTheStripeLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		keyCount     int
		wantRequests int
	}{
		{"no keys ask nothing", 0, 0},
		{"ten keys fit one request", 10, 1},
		{"eleven keys need two", 11, 2},
		{"twenty-five keys need three", 25, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := stripetest.New(t)
			fake.SeedProduct("p")
			keys := make([]string, 0, tt.keyCount)
			want := map[string]string{}
			for i := range tt.keyCount {
				key := fmt.Sprintf("key_%02d", i)
				keys = append(keys, key)
				want[key] = fake.SeedPrice("p", key, 100, "usd").ID
			}
			driver := newPriceDriver(t, fake, nil)

			got, err := driver.priceIDs(t.Context(), keys...)

			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, tt.wantRequests, priceListRequests(fake))
		})
	}
}

func TestPriceIDs_failures(t *testing.T) {
	t.Parallel()

	t.Run("a key no active price holds asks for a sync", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.SeedProduct("p")
		fake.SeedPrice("p", "key_a", 100, "usd")
		driver := newPriceDriver(t, fake, nil)

		_, err := driver.priceIDs(t.Context(), "key_a", "key_missing")

		require.ErrorIs(t, err, billing.ErrNotConfigured)
		assert.ErrorContains(t, err, `"key_missing"`)
	})

	t.Run("a provider error is returned", func(t *testing.T) {
		t.Parallel()
		fake := stripetest.New(t)
		fake.FailNext("/v1/prices", http.StatusBadRequest, 100)
		driver := newPriceDriver(t, fake, nil)

		_, err := driver.priceIDs(t.Context(), "key_a")

		require.Error(t, err)
		assert.NotErrorIs(t, err, billing.ErrNotConfigured)
	})
}

func TestPlanPriceChanges(t *testing.T) {
	t.Parallel()
	monthlySpec := billing.PriceSpec{Plan: "starter", ProductID: "p", LookupKey: "monthly", Interval: "monthly", AmountCents: 2900, Currency: "usd"}
	yearlySpec := billing.PriceSpec{Plan: "starter", ProductID: "p", LookupKey: "yearly", Interval: "yearly", AmountCents: 29000, Currency: "usd"}
	priced := func(id, key string, cents int64, currency, interval string) priceObject {
		price := priceObject{ID: id, LookupKey: key, UnitAmount: &cents, Currency: currency}
		price.Recurring = &struct {
			Interval  string `json:"interval"`
			UsageType string `json:"usage_type"`
		}{Interval: interval}
		return price
	}
	noAmount := priceObject{ID: "price_free", LookupKey: "monthly", Currency: "usd"}

	tests := []struct {
		name         string
		specs        []billing.PriceSpec
		active       []priceObject
		wantCreate   []priceCreation
		wantArchived []string
		wantDrift    []billing.Drift
	}{
		{
			name:       "creates a price whose key nobody holds",
			specs:      []billing.PriceSpec{monthlySpec},
			wantCreate: []priceCreation{{spec: monthlySpec}},
			wantDrift:  []billing.Drift{{Plan: "starter", Kind: billing.DriftMissing, Detail: "price monthly 2900 usd cents"}},
		},
		{
			name:   "leaves a matching price alone",
			specs:  []billing.PriceSpec{monthlySpec},
			active: []priceObject{priced("price_1", "monthly", 2900, "usd", "month")},
		},
		{
			name:         "a different amount transfers the key and archives the old price",
			specs:        []billing.PriceSpec{monthlySpec},
			active:       []priceObject{priced("price_1", "monthly", 1900, "usd", "month")},
			wantCreate:   []priceCreation{{spec: monthlySpec, transferKey: true}},
			wantArchived: []string{"price_1"},
			wantDrift:    []billing.Drift{{Plan: "starter", Kind: billing.DriftChanged, Detail: "price monthly: have 1900 usd cents, want 2900 usd cents"}},
		},
		{
			name:         "a different currency is a change",
			specs:        []billing.PriceSpec{monthlySpec},
			active:       []priceObject{priced("price_1", "monthly", 2900, "eur", "month")},
			wantCreate:   []priceCreation{{spec: monthlySpec, transferKey: true}},
			wantArchived: []string{"price_1"},
			wantDrift:    []billing.Drift{{Plan: "starter", Kind: billing.DriftChanged, Detail: "price monthly: have 2900 eur cents, want 2900 usd cents"}},
		},
		{
			name:         "a different interval is a change",
			specs:        []billing.PriceSpec{monthlySpec},
			active:       []priceObject{priced("price_1", "monthly", 2900, "usd", "year")},
			wantCreate:   []priceCreation{{spec: monthlySpec, transferKey: true}},
			wantArchived: []string{"price_1"},
			wantDrift:    []billing.Drift{{Plan: "starter", Kind: billing.DriftChanged, Detail: "price monthly: have 2900 usd cents, want 2900 usd cents"}},
		},
		{
			name:         "a price with no unit amount is a change",
			specs:        []billing.PriceSpec{monthlySpec},
			active:       []priceObject{noAmount},
			wantCreate:   []priceCreation{{spec: monthlySpec, transferKey: true}},
			wantArchived: []string{"price_free"},
			wantDrift:    []billing.Drift{{Plan: "starter", Kind: billing.DriftChanged, Detail: "price monthly: have no unit amount, want 2900 usd cents"}},
		},
		{
			name:         "an active price holding no wanted key is archived",
			specs:        []billing.PriceSpec{monthlySpec},
			active:       []priceObject{priced("price_1", "monthly", 2900, "usd", "month"), priced("price_old", "retired", 100, "usd", "month"), priced("price_bare", "", 100, "usd", "month")},
			wantArchived: []string{"price_old", "price_bare"},
			wantDrift: []billing.Drift{
				{Plan: "starter", Kind: billing.DriftChanged, Detail: "archive unused price price_old"},
				{Plan: "starter", Kind: billing.DriftChanged, Detail: "archive unused price price_bare"},
			},
		},
		{
			name:       "several specs are planned independently",
			specs:      []billing.PriceSpec{monthlySpec, yearlySpec},
			active:     []priceObject{priced("price_1", "monthly", 2900, "usd", "month")},
			wantCreate: []priceCreation{{spec: yearlySpec}},
			wantDrift:  []billing.Drift{{Plan: "starter", Kind: billing.DriftMissing, Detail: "price yearly 29000 usd cents"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			changes := planPriceChanges(tt.specs, tt.active)

			assert.Equal(t, tt.wantCreate, changes.create)
			archivedIDs := make([]string, 0, len(changes.archive))
			for _, price := range changes.archive {
				archivedIDs = append(archivedIDs, price.ID)
			}
			assert.ElementsMatch(t, tt.wantArchived, archivedIDs)
			assert.Equal(t, tt.wantDrift, changes.drift)
		})
	}
}

func TestStripeInterval(t *testing.T) {
	t.Parallel()
	tests := []struct {
		interval string
		want     string
		wantErr  bool
	}{
		{"monthly", "month", false},
		{"yearly", "year", false},
		{"", "", true},
		{"weekly", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.interval, func(t *testing.T) {
			t.Parallel()
			got, err := stripeInterval(tt.interval)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantErr, err != nil)
		})
	}
}
