package stripe_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/stripe"
	"github.com/meghrazchi/concord/internal/billing/stripe/stripetest"
)

func handle(t *testing.T, driver *stripe.Provider, header http.Header, body []byte) (billing.Event, error) {
	t.Helper()
	return driver.HandleWebhook(t.Context(), header, body)
}

func TestSignature(t *testing.T) {
	t.Parallel()
	body := stripetest.EventBody("evt_1", "invoice.paid", map[string]any{"customer": "cus_1"})
	signedAt := fixedNow
	rotatedOut := "whsec_old"

	tests := map[string]struct {
		secrets []string
		header  func() http.Header
		wantErr bool
	}{
		"a valid signature": {
			header: func() http.Header { return signedHeader(webhookSecret, signedAt, body) },
		},
		"the edge of the tolerance, past": {
			header: func() http.Header { return signedHeader(webhookSecret, signedAt.Add(-stripe.SignatureTolerance), body) },
		},
		"the edge of the tolerance, future": {
			header: func() http.Header { return signedHeader(webhookSecret, signedAt.Add(stripe.SignatureTolerance), body) },
		},
		"a timestamp one second too old": {
			header: func() http.Header {
				return signedHeader(webhookSecret, signedAt.Add(-stripe.SignatureTolerance-time.Second), body)
			},
			wantErr: true,
		},
		"a timestamp one second too far ahead": {
			header: func() http.Header {
				return signedHeader(webhookSecret, signedAt.Add(stripe.SignatureTolerance+time.Second), body)
			},
			wantErr: true,
		},
		"another secret": {
			header:  func() http.Header { return signedHeader("whsec_other", signedAt, body) },
			wantErr: true,
		},
		"a signature of another timestamp": {
			header: func() http.Header {
				return http.Header{stripe.SignatureHeader: {"t=" + strconv.FormatInt(signedAt.Unix()+1, 10) + ",v1=" + stripe.SignPayload(webhookSecret, signedAt.Unix(), body)}}
			},
			wantErr: true,
		},
		"no header": {header: func() http.Header { return http.Header{} }, wantErr: true},
		"a header with no v1": {header: func() http.Header {
			return http.Header{stripe.SignatureHeader: {"t=" + strconv.FormatInt(signedAt.Unix(), 10)}}
		}, wantErr: true},
		"only the v0 test scheme": {header: func() http.Header {
			return http.Header{stripe.SignatureHeader: {"t=" + strconv.FormatInt(signedAt.Unix(), 10) + ",v0=" + stripe.SignPayload(webhookSecret, signedAt.Unix(), body)}}
		}, wantErr: true},
		"a v1 of the wrong length": {header: func() http.Header {
			return http.Header{stripe.SignatureHeader: {"t=" + strconv.FormatInt(signedAt.Unix(), 10) + ",v1=abcd"}}
		}, wantErr: true},
		"a rotation, the new secret signs the second v1": {
			header: func() http.Header {
				ts := strconv.FormatInt(signedAt.Unix(), 10)
				return http.Header{stripe.SignatureHeader: {"t=" + ts + ",v1=" + stripe.SignPayload(rotatedOut, signedAt.Unix(), body) + ",v1=" + stripe.SignPayload(webhookSecret, signedAt.Unix(), body)}}
			},
		},
		"a rotation, only the old secret signed and it is still configured": {
			secrets: []string{webhookSecret, rotatedOut},
			header:  func() http.Header { return signedHeader(rotatedOut, signedAt, body) },
		},
		"a rotation, only the old secret signed and it is no longer configured": {
			header:  func() http.Header { return signedHeader(rotatedOut, signedAt, body) },
			wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			driver := newDriver(t, stripetest.New(t), tc.secrets...)
			event, err := handle(t, driver, tc.header(), body)
			if tc.wantErr {
				require.ErrorIs(t, err, billing.ErrInvalidSignature)
				assert.Empty(t, event)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, billing.Event{ID: "evt_1", Type: billing.EventPaymentRecovered, CustomerRef: "cus_1"}, event)
		})
	}

	t.Run("a tampered body", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		header := signedHeader(webhookSecret, signedAt, body)
		for name, tampered := range map[string][]byte{
			"one byte changed": []byte(strings.Replace(string(body), "cus_1", "cus_2", 1)),
			"a trailing space": append(append([]byte{}, body...), ' '),
			"empty":            nil,
		} {
			_, err := handle(t, driver, header, tampered)
			assert.ErrorIs(t, err, billing.ErrInvalidSignature, name)
		}
	})

	t.Run("a driver without a secret has no webhooks", func(t *testing.T) {
		t.Parallel()
		driver, err := stripe.New(stripe.Config{APIKey: "k"})
		require.NoError(t, err)
		_, err = handle(t, driver, signedHeader(webhookSecret, signedAt, body), body)
		assert.ErrorIs(t, err, billing.ErrUnsupported)
	})

	t.Run("a replayed request verifies again: the core remembers event IDs", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		header := signedHeader(webhookSecret, signedAt, body)
		first, err := handle(t, driver, header, body)
		require.NoError(t, err)
		second, err := handle(t, driver, header, body)
		require.NoError(t, err)
		assert.Equal(t, first.ID, second.ID, "the same event ID is what the core deduplicates on")
	})
}

func TestEventMapping(t *testing.T) {
	t.Parallel()
	due := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	priced := func(status string, prices ...string) map[string]any {
		items := make([]any, 0, len(prices))
		for _, id := range prices {
			items = append(items, map[string]any{"price": map[string]any{"id": "price_x", "product": id}})
		}
		return map[string]any{"customer": "cus_1", "status": status, "items": map[string]any{"data": items}}
	}
	tests := map[string]struct {
		eventType string
		object    map[string]any
		want      billing.Event
	}{
		"subscription created maps its product to a plan":  {"customer.subscription.created", priced("active", "concord_starter"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "starter"}},
		"subscription updated to another plan":             {"customer.subscription.updated", priced("active", "concord_growth"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "growth"}},
		"a trial is the plan":                              {"customer.subscription.updated", priced("trialing", "concord_growth"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "growth"}},
		"past due keeps the plan; the invoice event pays":  {"customer.subscription.updated", priced("past_due", "concord_growth"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "growth"}},
		"any item of the subscription may name the plan":   {"customer.subscription.updated", priced("active", "concord_other", "concord_growth"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1", Plan: "growth"}},
		"a product that is not Concord's names no plan":    {"customer.subscription.updated", priced("active", "concord_unknown"), billing.Event{Type: billing.EventPlanChanged, CustomerRef: "cus_1"}},
		"a canceled subscription ends the plan":            {"customer.subscription.updated", priced("canceled", "concord_growth"), billing.Event{Type: billing.EventPlanEnded, CustomerRef: "cus_1"}},
		"an expired incomplete subscription ends the plan": {"customer.subscription.updated", priced("incomplete_expired", "concord_growth"), billing.Event{Type: billing.EventPlanEnded, CustomerRef: "cus_1"}},
		"an incomplete subscription changes nothing":       {"customer.subscription.created", priced("incomplete", "concord_growth"), billing.Event{Type: billing.EventIgnored, CustomerRef: "cus_1"}},
		"a paused subscription changes nothing":            {"customer.subscription.updated", priced("paused", "concord_growth"), billing.Event{Type: billing.EventIgnored, CustomerRef: "cus_1"}},
		"subscription deleted":                             {"customer.subscription.deleted", priced("canceled", "concord_growth"), billing.Event{Type: billing.EventPlanEnded, CustomerRef: "cus_1"}},
		"invoice payment failed":                           {"invoice.payment_failed", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventPaymentFailed, CustomerRef: "cus_1"}},
		"a charged invoice has no due date to wait for":    {"invoice.payment_failed", map[string]any{"customer": "cus_1", "collection_method": "charge_automatically", "due_date": due.Unix()}, billing.Event{Type: billing.EventPaymentFailed, CustomerRef: "cus_1"}},
		"a net-terms invoice counts from its due date":     {"invoice.payment_failed", map[string]any{"customer": "cus_1", "collection_method": "send_invoice", "due_date": due.Unix()}, billing.Event{Type: billing.EventPaymentFailed, CustomerRef: "cus_1", DueAt: due}},
		"payment intent failed":                            {"payment_intent.payment_failed", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventPaymentFailed, CustomerRef: "cus_1"}},
		"invoice paid":                                     {"invoice.paid", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventPaymentRecovered, CustomerRef: "cus_1"}},
		"payment intent succeeded":                         {"payment_intent.succeeded", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventPaymentRecovered, CustomerRef: "cus_1"}},
		"payment intent processing is pending":             {"payment_intent.processing", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventPaymentPending, CustomerRef: "cus_1"}},
		"an expanded customer object":                      {"invoice.paid", map[string]any{"customer": map[string]any{"id": "cus_1"}}, billing.Event{Type: billing.EventPaymentRecovered, CustomerRef: "cus_1"}},
		"a payment with no customer names none":            {"payment_intent.succeeded", map[string]any{}, billing.Event{Type: billing.EventPaymentRecovered}},
		"an event type the core does not act on":           {"customer.created", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventIgnored, CustomerRef: "cus_1"}},
		"a payment method change":                          {"payment_method.attached", map[string]any{"customer": "cus_1"}, billing.Event{Type: billing.EventIgnored, CustomerRef: "cus_1"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			driver := newDriver(t, stripetest.New(t))
			body := stripetest.EventBody("evt_x", tc.eventType, tc.object)
			got, err := handle(t, driver, signedHeader(webhookSecret, fixedNow, body), body)
			require.NoError(t, err)
			tc.want.ID = "evt_x"
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCreditPurchaseEvents(t *testing.T) {
	t.Parallel()
	paid := map[string]any{
		"id": "pi_1", "customer": "cus_1", "amount": 5000, "amount_received": 4900, "currency": "USD",
		"metadata": map[string]any{"concord_purpose": "credit_purchase"},
	}
	tests := map[string]struct {
		eventType string
		object    map[string]any
		want      billing.Event
	}{
		"a succeeded credit purchase credits the amount received": {
			"payment_intent.succeeded", paid,
			billing.Event{Type: billing.EventCreditPurchased, CustomerRef: "cus_1", PaymentID: "pi_1", Amount: 4900, Currency: "usd"},
		},
		"the amount falls back to the amount": {
			"payment_intent.succeeded",
			map[string]any{"id": "pi_2", "customer": "cus_1", "amount": 700, "currency": "eur", "metadata": map[string]any{"concord_purpose": "credit_purchase"}},
			billing.Event{Type: billing.EventCreditPurchased, CustomerRef: "cus_1", PaymentID: "pi_2", Amount: 700, Currency: "eur"},
		},
		"a pending credit purchase changes nothing": {
			"payment_intent.processing", paid,
			billing.Event{Type: billing.EventIgnored, CustomerRef: "cus_1"},
		},
		"a failed credit purchase is a payment failure": {
			"payment_intent.payment_failed", paid,
			billing.Event{Type: billing.EventPaymentFailed, CustomerRef: "cus_1"},
		},
		"a refund of a credit purchase": {
			"charge.refunded",
			map[string]any{"payment_intent": "pi_credit", "refunded": true},
			billing.Event{Type: billing.EventCreditPurchaseReversed, CustomerRef: "cus_9", PaymentID: "pi_credit"},
		},
		"a partial refund changes nothing": {
			"charge.refunded",
			map[string]any{"payment_intent": "pi_credit", "refunded": false},
			billing.Event{Type: billing.EventIgnored},
		},
		"a dispute of a credit purchase": {
			"charge.dispute.created",
			map[string]any{"payment_intent": "pi_credit"},
			billing.Event{Type: billing.EventCreditPurchaseReversed, CustomerRef: "cus_9", PaymentID: "pi_credit"},
		},
		"a refund of a subscription payment": {
			"charge.refunded",
			map[string]any{"payment_intent": "pi_plan", "refunded": true},
			billing.Event{Type: billing.EventIgnored},
		},
		"a charge with no payment intent": {
			"charge.dispute.created",
			map[string]any{},
			billing.Event{Type: billing.EventIgnored},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fake := stripetest.New(t)
			fake.AddPaymentIntent("pi_credit", "cus_9", true)
			fake.AddPaymentIntent("pi_plan", "cus_9", false)
			driver := newDriver(t, fake)
			body := stripetest.EventBody("evt_c", tc.eventType, tc.object)
			got, err := handle(t, driver, signedHeader(webhookSecret, fixedNow, body), body)
			require.NoError(t, err)
			tc.want.ID = "evt_c"
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("an unreadable payment intent is an error the provider retries", func(t *testing.T) {
		t.Parallel()
		driver := newDriver(t, stripetest.New(t))
		body := stripetest.EventBody("evt_c", "charge.dispute.created", map[string]any{"payment_intent": "pi_missing"})
		_, err := handle(t, driver, signedHeader(webhookSecret, fixedNow, body), body)
		require.Error(t, err)
	})
}

func TestMalformedEventsAreRefusedEvenWhenSigned(t *testing.T) {
	t.Parallel()
	driver := newDriver(t, stripetest.New(t))
	for name, body := range map[string]string{
		"not JSON":                     `not json`,
		"no event ID":                  `{"type":"invoice.paid","data":{"object":{}}}`,
		"no event type":                `{"id":"evt_1","data":{"object":{}}}`,
		"an object of the wrong shape": `{"id":"evt_1","type":"invoice.paid","data":{"object":[1]}}`,
	} {
		_, err := handle(t, driver, signedHeader(webhookSecret, fixedNow, []byte(body)), []byte(body))
		assert.ErrorIs(t, err, billing.ErrInvalidSignature, name)
	}
}

func TestPlanForProductIsOptional(t *testing.T) {
	t.Parallel()
	driver, err := stripe.New(stripe.Config{APIKey: "k", WebhookSecrets: []string{webhookSecret}, Now: func() time.Time { return fixedNow }})
	require.NoError(t, err)
	body := stripetest.EventBody("evt_1", "customer.subscription.updated", map[string]any{
		"customer": "cus_1", "status": "active", "items": map[string]any{"data": []any{map[string]any{"price": map[string]any{"product": "concord_growth"}}}},
	})
	got, err := handle(t, driver, signedHeader(webhookSecret, fixedNow, body), body)
	require.NoError(t, err)
	assert.Equal(t, billing.Event{ID: "evt_1", Type: billing.EventPlanChanged, CustomerRef: "cus_1"}, got)
}

func TestParseSignatureHeader(t *testing.T) {
	t.Parallel()
	good := stripe.SignPayload("s", 1, nil)
	tests := map[string]struct {
		header    string
		wantTime  int64
		wantCount int
		wantErr   bool
	}{
		"one signature":            {"t=1700000000,v1=" + good, 1700000000, 1, false},
		"two signatures":           {"t=1,v1=" + good + ",v1=" + good, 1, 2, false},
		"order does not matter":    {"v1=" + good + ",t=5", 5, 1, false},
		"spaces after commas":      {"t=5, v1=" + good, 5, 1, false},
		"unknown keys are skipped": {"t=5,v0=ab,x=y,v1=" + good, 5, 1, false},
		"an item without equals":   {"t=5,junk,v1=" + good, 5, 1, false},
		"a bad hex v1 is skipped":  {"t=5,v1=zz,v1=" + good, 5, 1, false},
		"empty":                    {"", 0, 0, true},
		"no timestamp":             {"v1=" + good, 0, 0, true},
		"a zero timestamp":         {"t=0,v1=" + good, 0, 0, true},
		"a negative timestamp":     {"t=-5,v1=" + good, 0, 0, true},
		"a text timestamp":         {"t=now,v1=" + good, 0, 0, true},
		"two timestamps":           {"t=1,t=2,v1=" + good, 0, 0, true},
		"no usable v1":             {"t=5,v1=zz", 0, 0, true},
		"too many items":           {"t=5," + strings.Repeat("v0=a,", 20) + "v1=" + good, 0, 0, true},
		"an oversize header":       {"t=5,v1=" + good + "," + strings.Repeat("x", 3000), 0, 0, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := stripe.ParseSignatureHeader(tc.header)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantTime, got.Timestamp)
			assert.Len(t, got.V1, tc.wantCount)
		})
	}
}

// FuzzParseSignatureHeader: the parser never panics, and what it accepts
// has a positive timestamp and at least one 32-byte signature, within the
// bounds that cap the work a hostile header costs.
func FuzzParseSignatureHeader(f *testing.F) {
	good := stripe.SignPayload("s", 1, nil)
	for _, seed := range []string{
		"", "t=1,v1=" + good, "t=1,v1=" + good + ",v1=" + good, "v1=" + good, "t=,v1=", "t=1,t=2,v1=" + good,
		"t=-1,v1=" + good, "t=99999999999999999999,v1=" + good, "t=1,v0=00,v1=zz", ",,,", "=,=", "t=1,v1=" + strings.ToUpper(good),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, header string) {
		got, err := stripe.ParseSignatureHeader(header)
		if err != nil {
			assert.Zero(t, got.Timestamp)
			return
		}
		assert.Positive(t, got.Timestamp)
		assert.NotEmpty(t, got.V1)
		assert.LessOrEqual(t, len(header), 2048)
		for _, signature := range got.V1 {
			assert.Len(t, signature, 32)
		}
	})
}
