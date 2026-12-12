package httpapi_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const mailboxSharesPath = "/v1/domains/dom_1/mailboxes/mbx_1/shares"

func testMailboxShare(rights corev1.MailboxShareRights) *corev1.MailboxShare {
	return &corev1.MailboxShare{
		DomainId: "dom_1", MailboxId: "mbx_1", GranteeMailboxId: "mbx_2", Rights: rights, CreateTime: timestamppb.New(fixedTime),
	}
}

func (f *fakeCore) PutMailboxShare(_ context.Context, r *connect.Request[corev1.PutMailboxShareRequest]) (*connect.Response[corev1.PutMailboxShareResponse], error) {
	if err := f.record("PutMailboxShare", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.PutMailboxShareResponse{Share: testMailboxShare(r.Msg.GetRights())}), nil
}

func (f *fakeCore) DeleteMailboxShare(_ context.Context, r *connect.Request[corev1.DeleteMailboxShareRequest]) (*connect.Response[corev1.DeleteMailboxShareResponse], error) {
	if err := f.record("DeleteMailboxShare", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteMailboxShareResponse{}), nil
}

func (f *fakeCore) ListMailboxShares(_ context.Context, r *connect.Request[corev1.ListMailboxSharesRequest]) (*connect.Response[corev1.ListMailboxSharesResponse], error) {
	if err := f.record("ListMailboxShares", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMailboxSharesResponse{Shares: []*corev1.MailboxShare{
		testMailboxShare(corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ),
	}}), nil
}

func TestMailboxShareEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "PUT", path: mailboxSharesPath + "/mbx_2", body: `{"rights":"read_write"}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	put := core.last().msg.(*corev1.PutMailboxShareRequest)
	assert.Equal(t, "dom_1", put.GetDomainId())
	assert.Equal(t, "mbx_1", put.GetMailboxId())
	assert.Equal(t, "mbx_2", put.GetGranteeMailboxId())
	assert.Equal(t, corev1.MailboxShareRights_MAILBOX_SHARE_RIGHTS_READ_WRITE, put.GetRights())
	body := decode(t, recorder)
	assert.Equal(t, "read_write", body["rights"])
	assert.Equal(t, "mbx_2", body["grantee_mailbox_id"])

	recorder = do(t, api, reqSpec{method: "GET", path: mailboxSharesPath})
	require.Equal(t, 200, recorder.Code)
	data := decode(t, recorder)["data"].([]any)
	require.Len(t, data, 1)
	assert.Equal(t, "read", data[0].(map[string]any)["rights"])

	recorder = do(t, api, reqSpec{method: "DELETE", path: mailboxSharesPath + "/mbx_2"})
	require.Equal(t, 204, recorder.Code)
	del := core.last().msg.(*corev1.DeleteMailboxShareRequest)
	assert.Equal(t, "mbx_2", del.GetGranteeMailboxId())
}

func TestMailboxShareValidation(t *testing.T) {
	t.Parallel()
	cases := map[string]reqSpec{
		"no rights":      {method: "PUT", path: mailboxSharesPath + "/mbx_2", body: `{}`},
		"unknown rights": {method: "PUT", path: mailboxSharesPath + "/mbx_2", body: `{"rights":"send_as"}`},
		"extra field":    {method: "PUT", path: mailboxSharesPath + "/mbx_2", body: `{"rights":"read","org_id":"org_2"}`},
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

func TestMailboxShareRefusalsAreProblemDocuments(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.Errorf(reason.QuotaExceeded, "a mailbox can be shared with at most 50 mailboxes"))
	recorder := do(t, api, reqSpec{method: "PUT", path: mailboxSharesPath + "/mbx_2", body: `{"rights":"read"}`})
	require.Equal(t, 429, recorder.Code, recorder.Body.String())
	assert.Equal(t, string(reason.QuotaExceeded), decode(t, recorder)["reason"])
}
