package stripetest_test

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

// send posts or gets form to the fake with its API key and returns the
// status and body.
func send(t *testing.T, fake *stripetest.Server, method, path string, form url.Values) (int, string) {
	t.Helper()
	target := fake.URL + path
	var body io.Reader
	if method == http.MethodGet {
		target += "?" + form.Encode()
	} else {
		body = strings.NewReader(form.Encode())
	}
	request, err := http.NewRequestWithContext(t.Context(), method, target, body)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+stripetest.APIKey)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := fake.Client().Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, string(raw)
}

func TestFakeRefusesWhatStripeRefuses(t *testing.T) {
	t.Parallel()
	validPrice := func() url.Values {
		return url.Values{"product": {"p"}, "currency": {"usd"}, "unit_amount": {"100"}, "recurring[interval]": {"month"}}
	}
	without := func(form url.Values, key string) url.Values {
		form.Del(key)
		return form
	}
	tests := []struct {
		name       string
		method     string
		path       string
		form       url.Values
		wantStatus int
		wantCode   string
	}{
		{"a product without a name", http.MethodPost, "/v1/products", url.Values{"id": {"p"}}, http.StatusBadRequest, "parameter_missing"},
		{"a product that exists", http.MethodPost, "/v1/products", url.Values{"id": {"p"}, "name": {"P"}}, http.StatusBadRequest, "resource_already_exists"},
		{"an unknown product", http.MethodGet, "/v1/products/nope", nil, http.StatusNotFound, "resource_missing"},
		{"an unsupported product call", http.MethodDelete, "/v1/products/p", nil, http.StatusNotFound, "resource_missing"},
		{"a price with a non-numeric amount", http.MethodPost, "/v1/prices", func() url.Values { f := validPrice(); f.Set("unit_amount", "ten"); return f }(), http.StatusBadRequest, "parameter_invalid_integer"},
		{"a price with a negative amount", http.MethodPost, "/v1/prices", func() url.Values { f := validPrice(); f.Set("unit_amount", "-1"); return f }(), http.StatusBadRequest, "parameter_invalid_integer"},
		{"a price without a currency", http.MethodPost, "/v1/prices", without(validPrice(), "currency"), http.StatusBadRequest, "parameter_invalid_integer"},
		{"a price of an unknown product", http.MethodPost, "/v1/prices", func() url.Values { f := validPrice(); f.Set("product", "nope"); return f }(), http.StatusBadRequest, "resource_missing"},
		{"a metered price of an unknown meter", http.MethodPost, "/v1/prices", func() url.Values {
			f := validPrice()
			f.Set("recurring[usage_type]", "metered")
			f.Set("recurring[meter]", "mtr_nope")
			return f
		}(), http.StatusBadRequest, "resource_missing"},
		{"a price taking a held lookup key without transfer", http.MethodPost, "/v1/prices", func() url.Values { f := validPrice(); f.Set("lookup_key", "held"); return f }(), http.StatusBadRequest, "lookup_key_already_exists"},
		{"an update of an unknown price", http.MethodPost, "/v1/prices/price_9999", url.Values{"active": {"false"}}, http.StatusNotFound, "resource_missing"},
		{"a meter without an aggregation", http.MethodPost, "/v1/billing/meters", url.Values{"event_name": {"e"}}, http.StatusBadRequest, "parameter_missing"},
		{"an unsupported meter call", http.MethodDelete, "/v1/billing/meters", nil, http.StatusNotFound, "resource_missing"},
		{"a meter event without a customer", http.MethodPost, "/v1/billing/meter_events", url.Values{"identifier": {"i"}, "event_name": {"e"}}, http.StatusBadRequest, "parameter_missing"},
		{"a portal session without a customer", http.MethodPost, "/v1/billing_portal/sessions", nil, http.StatusBadRequest, "parameter_missing"},
		{"a checkout session without a price", http.MethodPost, "/v1/checkout/sessions", url.Values{"customer": {"cus_1"}}, http.StatusBadRequest, "parameter_missing"},
		{"an unknown payment intent", http.MethodGet, "/v1/payment_intents/pi_nope", nil, http.StatusNotFound, "resource_missing"},
		{"an update of an unknown customer", http.MethodPost, "/v1/customers/cus_9999", nil, http.StatusNotFound, "resource_missing"},
		{"an update of an unknown configuration", http.MethodPost, "/v1/payment_method_configurations/pmc_9999", nil, http.StatusNotFound, "resource_missing"},
		{"an unknown path", http.MethodGet, "/v1/nothing", nil, http.StatusNotFound, "resource_missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := stripetest.New(t)
			fake.SeedProduct("p")
			fake.SeedPrice("p", "held", 100, "usd")

			status, body := send(t, fake, tt.method, tt.path, tt.form)

			assert.Equal(t, tt.wantStatus, status, body)
			assert.Contains(t, body, `"`+tt.wantCode+`"`)
		})
	}
}

func TestFakeRefusesAnUnauthenticatedCaller(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.URL+"/v1/prices", http.NoBody)
	require.NoError(t, err)

	response, err := fake.Client().Do(request)

	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
}

func TestFakeAnswersAnEmptyListWhenAskedForTooManyLookupKeys(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("p")
	fake.SeedPrice("p", "k0", 100, "usd")
	form := url.Values{"active": {"true"}}
	for _, key := range []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7", "k8", "k9", "k10"} {
		form.Add("lookup_keys[]", key)
	}

	status, body := send(t, fake, http.MethodGet, "/v1/prices", form)

	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"data":[]`, "Stripe allows ten keys; the fake does not pretend to find more")
}

func TestFakeHoldsOnePriceAtATimePerLookupKey(t *testing.T) {
	t.Parallel()
	fake := stripetest.New(t)
	fake.SeedProduct("p")
	old := fake.SeedPrice("p", "held", 100, "usd")
	form := url.Values{"product": {"p"}, "currency": {"usd"}, "unit_amount": {"200"}, "recurring[interval]": {"month"}, "lookup_key": {"held"}, "transfer_lookup_key": {"true"}}

	status, body := send(t, fake, http.MethodPost, "/v1/prices", form)

	require.Equal(t, http.StatusOK, status, body)
	current, found := fake.ActivePrice("held")
	require.True(t, found)
	assert.Equal(t, int64(200), current.UnitAmount)
	assert.NotEqual(t, old.ID, current.ID)
	assert.Len(t, fake.Prices(), 2)
	assert.Empty(t, fake.Prices()[0].LookupKey, "the key moved off the old price")
}
