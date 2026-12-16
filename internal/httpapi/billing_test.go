package httpapi_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

func TestCreateCheckout(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/checkout", body: `{"plan":"growth","interval":"yearly"}`})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req, ok := core.last().msg.(*corev1.CreateCheckoutSessionRequest)
	require.True(t, ok)
	assert.Equal(t, "growth", req.GetPlan())
	assert.Equal(t, "yearly", req.GetInterval())
	assert.Equal(t, "https://pay.example/checkout/growth", decode(t, recorder)["url"])
}

func TestCreateCheckoutRejectsBadBodies(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for name, body := range map[string]string{
		"no plan":          `{}`,
		"a plan with junk": `{"plan":"gro\u0000wth"}`,
		"a long plan":      `{"plan":"` + string(make([]byte, 65)) + `"}`,
		"a bad interval":   `{"plan":"growth","interval":"daily"}`,
		"an unknown field": `{"plan":"growth","price":"price_1"}`,
		"no body":          ``,
	} {
		recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/checkout", body: body})
		assert.Equal(t, 400, recorder.Code, name)
		assert.Equal(t, "INVALID_ARGUMENT", decode(t, recorder)["reason"], name)
	}
	assert.Zero(t, core.callCount(), "an invalid request never reaches the core")

	core.setFail(connect.NewError(connect.CodePermissionDenied, nil))
	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/checkout", body: `{"plan":"growth"}`})
	assert.Equal(t, 403, recorder.Code)
}

func TestCreatePortal(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/billing/portal"})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "https://pay.example/portal", decode(t, recorder)["url"])
	assert.Equal(t, 1, core.callCount())
}
