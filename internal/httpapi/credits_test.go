package httpapi_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func TestGetCredits(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/credits"})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	body := decode(t, recorder)
	assert.EqualValues(t, 2500, body["balance"])
	assert.Equal(t, "usd", body["currency"])
	assert.Equal(t, "2027-01-16T10:00:00Z", body["next_expiry_at"])
	assert.EqualValues(t, 500, body["next_expiry_amount"])
	assert.Equal(t, 1, core.callCount())

	core.setFail(connect.NewError(connect.CodePermissionDenied, nil))
	assert.Equal(t, 403, do(t, api, reqSpec{method: "GET", path: "/v1/credits"}).Code)
}

func TestListCreditLedger(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/credits/ledger?limit=2&cursor=abc"})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req, ok := core.last().msg.(*corev1.ListCreditLedgerRequest)
	require.True(t, ok)
	assert.EqualValues(t, 2, req.GetPageSize())
	assert.Equal(t, "abc", req.GetPageToken())
	body := decode(t, recorder)
	assert.Equal(t, "next", body["next_cursor"])
	entries, ok := body["data"].([]any)
	require.True(t, ok)
	require.Len(t, entries, 2)
	reversal, ok := entries[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "reversal", reversal["kind"])
	assert.Equal(t, "cre_1", reversal["reverses"])
	assert.Nil(t, reversal["expires_at"])
	gift, ok := entries[1].(map[string]any)
	require.True(t, ok)
	assert.Nil(t, gift["reverses"])
	assert.NotNil(t, gift["expires_at"])

	for _, query := range []string{"limit=0", "limit=101", "limit=x"} {
		assert.Equal(t, 400, do(t, api, reqSpec{method: "GET", path: "/v1/credits/ledger?" + query}).Code, query)
	}
}

func TestOrganizationsCannotWriteCredits(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, method := range []string{"POST", "PATCH", "PUT", "DELETE"} {
		for _, path := range []string{"/v1/credits", "/v1/credits/ledger"} {
			recorder := do(t, api, reqSpec{method: method, path: path, body: `{"amount":100}`})
			assert.Contains(t, []int{404, 405}, recorder.Code, "%s %s", method, path)
		}
	}
	assert.Zero(t, core.callCount())
}

func TestCreateCreditCheckout(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/credits/checkout", body: `{"amount":5000}`})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req, ok := core.last().msg.(*corev1.CreateCreditCheckoutSessionRequest)
	require.True(t, ok)
	assert.EqualValues(t, 5000, req.GetAmount())
	assert.Equal(t, "https://pay.example/credits", decode(t, recorder)["url"])

	before := core.callCount()
	for name, body := range map[string]string{
		"no amount":        `{}`,
		"zero":             `{"amount":0}`,
		"negative":         `{"amount":-5}`,
		"a text amount":    `{"amount":"5"}`,
		"an unknown field": `{"amount":5,"currency":"eur"}`,
		"no body":          ``,
	} {
		recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/credits/checkout", body: body})
		assert.Equal(t, 400, recorder.Code, name)
	}
	assert.Equal(t, before, core.callCount(), "an invalid request never reaches the core")
}
