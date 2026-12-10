package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const appPasswordsPath = "/v1/domains/dom_1/mailboxes/mbx_1/app-passwords"

func TestAppPasswordEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: appPasswordsPath, headers: idem, body: `{"label":"Pixel 9"}`})
	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	cr := core.last().msg.(*corev1.CreateAppPasswordRequest)
	assert.Equal(t, "dom_1", cr.GetDomainId())
	assert.Equal(t, "mbx_1", cr.GetMailboxId())
	assert.Equal(t, "Pixel 9", cr.GetLabel())
	assert.Equal(t, "k-1", cr.GetIdempotencyKey())
	body := decode(t, recorder)
	assert.Equal(t, appPasswordSecretCanary, body["secret"], "the secret is in the create response")
	apw := body["app_password"].(map[string]any)
	assert.Equal(t, "apw_1", apw["id"])
	assert.Equal(t, "Pixel 9", apw["label"])
	assert.Nil(t, apw["revoked_at"])
	assert.Nil(t, apw["last_used_at"])

	core.next = "c2"
	recorder = do(t, api, reqSpec{method: "GET", path: appPasswordsPath + "?limit=5&cursor=c1"})
	require.Equal(t, 200, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), appPasswordSecretCanary)
	assert.NotContains(t, recorder.Body.String(), "secret")
	lr := core.last().msg.(*corev1.ListAppPasswordsRequest)
	assert.Equal(t, "mbx_1", lr.GetMailboxId())
	assert.Equal(t, int32(5), lr.GetPage().GetPageSize())
	assert.Equal(t, "c1", lr.GetPage().GetPageToken())
	page := decode(t, recorder)
	assert.Equal(t, "c2", page["next_cursor"])
	data := page["data"].([]any)
	require.Len(t, data, 2)
	assert.Equal(t, "2026-01-02T03:04:05Z", data[1].(map[string]any)["revoked_at"])

	recorder = do(t, api, reqSpec{method: "DELETE", path: appPasswordsPath + "/apw_1"})
	require.Equal(t, 204, recorder.Code)
	rr := core.last().msg.(*corev1.RevokeAppPasswordRequest)
	assert.Equal(t, "mbx_1", rr.GetMailboxId())
	assert.Equal(t, "apw_1", rr.GetAppPasswordId())
	assert.Empty(t, rr.GetIdempotencyKey(), "the key is optional")
}

func TestAppPasswordValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]reqSpec{
		"no key":     {method: "POST", path: appPasswordsPath, body: `{"label":"x"}`},
		"no label":   {method: "POST", path: appPasswordsPath, headers: idem, body: `{}`},
		"long label": {method: "POST", path: appPasswordsPath, headers: idem, body: `{"label":"` + strings.Repeat("a", 257) + `"}`},
		"extra":      {method: "POST", path: appPasswordsPath, headers: idem, body: `{"label":"x","secret":"mine"}`},
		"bad id":     {method: "DELETE", path: appPasswordsPath + "/" + strings.Repeat("a", 200)},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			recorder := do(t, api, spec)
			require.Equal(t, 400, recorder.Code, recorder.Body.String())
			assert.Equal(t, 0, core.callCount(), "nothing reaches the core")
			assert.Equal(t, string(reason.InvalidArgument), decode(t, recorder)["reason"])
		})
	}
}

func TestAppPasswordCapIsAProblemDocument(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.Errorf(reason.QuotaExceeded, "a mailbox has at most 20 active app passwords"))
	recorder := do(t, api, reqSpec{method: "POST", path: appPasswordsPath, headers: idem, body: `{"label":"x"}`})
	require.Equal(t, 429, recorder.Code, recorder.Body.String())
	assert.Equal(t, string(reason.QuotaExceeded), decode(t, recorder)["reason"])
}
