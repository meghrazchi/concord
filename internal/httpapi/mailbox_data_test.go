package httpapi_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const dataRequestsPath = "/v1/domains/dom_1/mailboxes/mbx_1/data-requests"

func TestMailboxDataRequestEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: dataRequestsPath, headers: idem, body: `{"kind":"erase"}`})
	require.Equal(t, 202, recorder.Code, recorder.Body.String())
	created := core.last().msg.(*corev1.CreateMailboxDataRequestRequest)
	assert.Equal(t, "dom_1", created.GetDomainId())
	assert.Equal(t, "mbx_1", created.GetMailboxId())
	assert.Equal(t, corev1.MailboxDataRequestKind_MAILBOX_DATA_REQUEST_KIND_ERASE, created.GetKind())
	assert.Equal(t, "k-1", created.GetIdempotencyKey())
	body := decode(t, recorder)
	assert.Equal(t, "pending", body["status"])
	assert.Equal(t, "erase", body["kind"])
	assert.Nil(t, body["download_url"])

	recorder = do(t, api, reqSpec{method: "POST", path: dataRequestsPath, body: `{"kind":"export"}`})
	require.Equal(t, 202, recorder.Code, "the key is optional: a pending request is returned instead of a second one")
	assert.Empty(t, core.last().msg.(*corev1.CreateMailboxDataRequestRequest).GetIdempotencyKey())

	recorder = do(t, api, reqSpec{method: "GET", path: dataRequestsPath + "/mdr_1"})
	require.Equal(t, 200, recorder.Code)
	got := core.last().msg.(*corev1.GetMailboxDataRequestRequest)
	assert.Equal(t, "mdr_1", got.GetRequestId())
	body = decode(t, recorder)
	assert.Equal(t, "completed", body["status"])
	assert.Equal(t, dataRequestLinkCanary, body["download_url"])
	assert.EqualValues(t, 3, body["message_count"])
	assert.Equal(t, "2026-01-02T03:04:05Z", body["expires_at"])

	core.next = "c2"
	recorder = do(t, api, reqSpec{method: "GET", path: dataRequestsPath + "?limit=5&cursor=c1"})
	require.Equal(t, 200, recorder.Code)
	list := core.last().msg.(*corev1.ListMailboxDataRequestsRequest)
	assert.Equal(t, int32(5), list.GetPage().GetPageSize())
	assert.Equal(t, "c2", decode(t, recorder)["next_cursor"])
}

func TestMailboxDataRequestValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]reqSpec{
		"no kind":      {method: "POST", path: dataRequestsPath, body: `{}`},
		"unknown kind": {method: "POST", path: dataRequestsPath, body: `{"kind":"wipe"}`},
		"extra":        {method: "POST", path: dataRequestsPath, body: `{"kind":"erase","all":true}`},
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

func TestMailboxRetentionIsUpdatable(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: `{"retention_days":90}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	update := core.last().msg.(*corev1.UpdateMailboxRequest)
	require.NotNil(t, update.RetentionDays)
	assert.Equal(t, int32(90), update.GetRetentionDays())

	for _, body := range []string{`{"retention_days":-1}`, `{"retention_days":3651}`} {
		recorder = do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: body})
		assert.Equal(t, 400, recorder.Code, body)
	}
}
