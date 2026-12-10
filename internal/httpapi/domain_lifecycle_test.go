package httpapi_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func (f *fakeCore) UpdateDomain(_ context.Context, r *connect.Request[corev1.UpdateDomainRequest]) (*connect.Response[corev1.UpdateDomainResponse], error) {
	if err := f.record("UpdateDomain", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.UpdateDomainResponse{Domain: testDomain()}), nil
}

func (f *fakeCore) DeleteDomain(_ context.Context, r *connect.Request[corev1.DeleteDomainRequest]) (*connect.Response[corev1.DeleteDomainResponse], error) {
	if err := f.record("DeleteDomain", r.Header(), r.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.DeleteDomainResponse{}), nil
}

func TestUpdateDomainEndpoint(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	for _, paused := range []bool{true, false} {
		body := `{"paused":false}`
		if paused {
			body = `{"paused":true}`
		}
		recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: body})
		require.Equal(t, 200, recorder.Code, recorder.Body.String())
		req := core.last().msg.(*corev1.UpdateDomainRequest)
		assert.Equal(t, "dom_1", req.GetDomainId())
		require.NotNil(t, req.Paused, "false is sent, not dropped")
		assert.Equal(t, paused, req.GetPaused())
		assert.Equal(t, "dom_1", decode(t, recorder)["id"])
	}

	calls := core.callCount()
	for name, body := range map[string]string{"empty object": `{}`, "wrong type": `{"paused":"yes"}`, "unknown field": `{"paused":true,"name":"x"}`, "not json": `paused`} {
		recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: body})
		assert.Equal(t, 400, recorder.Code, name)
	}
	assert.Equal(t, calls, core.callCount(), "invalid requests never reach the core")

	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"paused":true}`, noAuth: true})
	assert.Equal(t, 401, recorder.Code)
}

func TestDeleteDomainEndpoint(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1"})
	require.Equal(t, 204, recorder.Code, recorder.Body.String())
	assert.Empty(t, recorder.Body.String())
	assert.Equal(t, "dom_1", core.last().msg.(*corev1.DeleteDomainRequest).GetDomainId())

	recorder = do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1", noAuth: true})
	assert.Equal(t, 401, recorder.Code)
}

func TestDeleteDomainInUseIsA409WithTheReason(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.Errorf(reason.DomainInUse, "The domain still has 1 mailbox(es). Delete them first, then delete the domain."))

	recorder := do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1"})
	require.Equal(t, 409, recorder.Code, recorder.Body.String())
	assert.Equal(t, "application/problem+json", recorder.Header().Get("Content-Type"))
	body := decode(t, recorder)
	assert.Equal(t, "DOMAIN_IN_USE", body["reason"])
	assert.Contains(t, body["detail"], "Delete them first")
}
