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

func TestUpdateDomainSwitchesTheDKIMMode(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for mode, want := range map[string]corev1.DKIMMode{
		"direct": corev1.DKIMMode_DKIM_MODE_DIRECT, "delegated": corev1.DKIMMode_DKIM_MODE_DELEGATED,
	} {
		recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"dkim_mode":"` + mode + `"}`})
		require.Equal(t, 200, recorder.Code, recorder.Body.String())
		req := core.last().msg.(*corev1.UpdateDomainRequest)
		assert.Equal(t, want, req.GetDkimMode())
		assert.Nil(t, req.Paused, "only the mode is sent")
		assert.Equal(t, "delegated", decode(t, recorder)["dkim_mode"], "the domain carries its mode")
	}

	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"paused":true,"dkim_mode":"delegated"}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.UpdateDomainRequest)
	assert.True(t, req.GetPaused())
	assert.Equal(t, corev1.DKIMMode_DKIM_MODE_DELEGATED, req.GetDkimMode(), "both changes in one call")

	calls := core.callCount()
	for name, body := range map[string]string{"unknown mode": `{"dkim_mode":"cname"}`, "empty mode": `{"dkim_mode":""}`, "wrong type": `{"dkim_mode":1}`} {
		recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: body})
		assert.Equal(t, 400, recorder.Code, name)
	}
	assert.Equal(t, calls, core.callCount(), "invalid requests never reach the core")
}

func TestUpdateDomainSwitchesTracking(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, enabled := range []bool{true, false} {
		body := `{"tracking_enabled":false}`
		if enabled {
			body = `{"tracking_enabled":true}`
		}
		recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: body})
		require.Equal(t, 200, recorder.Code, recorder.Body.String())
		req := core.last().msg.(*corev1.UpdateDomainRequest)
		require.NotNil(t, req.TrackingEnabled, "false is sent, not dropped")
		assert.Equal(t, enabled, req.GetTrackingEnabled())
		assert.Nil(t, req.Paused, "only tracking is sent")
		got := decode(t, recorder)
		assert.Equal(t, false, got["tracking_enabled"], "the domain carries its tracking state")
		assert.Equal(t, false, got["tracking_certificate_ready"])
	}

	calls := core.callCount()
	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"tracking_enabled":"yes"}`})
	assert.Equal(t, 400, recorder.Code)
	assert.Equal(t, calls, core.callCount(), "invalid requests never reach the core")
}

func TestTrackingNotReadyIsA422WithTheReason(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.TrackingNotReady, "publish the CNAME", nil))
	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"tracking_enabled":true}`})
	require.Equal(t, 422, recorder.Code, recorder.Body.String())
	assert.Equal(t, "TRACKING_NOT_READY", decode(t, recorder)["reason"])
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

func TestSendCarriesTheTrackingChoice(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	headers := map[string]string{"Idempotency-Key": "k-1"}
	base := `{"from":"a@example.com","to":["ok@example.org"],"subject":"hi","text":"t"`

	for body, want := range map[string]*bool{base + `}`: nil, base + `,"tracking":true}`: new(true), base + `,"tracking":false}`: new(false)} {
		recorder := do(t, api, reqSpec{method: "POST", path: "/v1/send/transactional", headers: headers, body: body})
		require.Equal(t, 202, recorder.Code, recorder.Body.String())
		assert.Equal(t, want, core.last().msg.(*corev1.SendMessageRequest).Tracking, body)
	}

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/send/transactional", headers: headers, body: base + `,"tracking":"yes"}`})
	assert.Equal(t, 400, recorder.Code)
}

func TestUpdateDomainSetsBIMI(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{
		method: "PATCH", path: "/v1/domains/dom_1",
		body: `{"bimi_logo_url":"https://brand.example.com/logo.svg","bimi_certificate_url":""}`,
	})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.UpdateDomainRequest)
	assert.Equal(t, "https://brand.example.com/logo.svg", req.GetBimiLogoUrl())
	require.NotNil(t, req.BimiCertificateUrl, "an empty string is sent: it removes the certificate")
	assert.Empty(t, req.GetBimiCertificateUrl())
	assert.Nil(t, req.Paused, "only BIMI is sent")
	got := decode(t, recorder)
	assert.Equal(t, "https://brand.example.com/logo.svg", got["bimi_logo_url"], "the domain carries its BIMI settings")
	assert.Empty(t, got["bimi_certificate_url"])

	calls := core.callCount()
	recorder = do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1", body: `{"bimi_logo_url":5}`})
	assert.Equal(t, 400, recorder.Code)
	assert.Equal(t, calls, core.callCount(), "invalid requests never reach the core")
}

func TestDNSPlanExplainsAWithheldBIMIRecord(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t, nil)
	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/dns-plan"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, testBIMINotice, decode(t, recorder)["bimi_notice"])
}
