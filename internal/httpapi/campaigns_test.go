package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const campaignBody = `{"name":"December offer","domain_id":"dom_1","audience_id":"aud_1","template_slug":"promo",` +
	`"from":"news@example.com","variables":{"offer":"20%"}}`

func TestCreateCampaign(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/campaigns", headers: idem, body: campaignBody})

	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.CreateCampaignRequest)
	assert.Equal(t, "k-1", req.GetIdempotencyKey())
	assert.Equal(t, "aud_1", req.GetAudienceId())
	assert.Equal(t, "promo", req.GetTemplateSlug())
	assert.Equal(t, "20%", req.GetVariables().AsMap()["offer"])
	body := decode(t, recorder)
	assert.Equal(t, "cmp_1", body["id"])
	assert.Equal(t, "draft", body["status"])
	assert.Equal(t, "aud_1", body["audience_id"])
	assert.Nil(t, body["failure_reason"])
	counts := body["counts"].(map[string]any)
	assert.InDelta(t, 7, counts["sent"], 0)
	assert.InDelta(t, 2, counts["suppressed"], 0)
}

func TestCreateCampaignRefusesBadRequests(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	cases := map[string]reqSpec{
		"no idempotency key": {method: "POST", path: "/v1/campaigns", body: campaignBody},
		"no name":            {method: "POST", path: "/v1/campaigns", headers: idem, body: strings.Replace(campaignBody, "December offer", "", 1)},
		"no audience":        {method: "POST", path: "/v1/campaigns", headers: idem, body: `{"name":"x","domain_id":"dom_1","template_slug":"promo","from":"a@example.com"}`},
		"unknown field":      {method: "POST", path: "/v1/campaigns", headers: idem, body: `{"name":"x","send_now":true}`},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := core.callCount()
			recorder := do(t, api, spec)
			require.Equal(t, 400, recorder.Code, recorder.Body.String())
			assert.Equal(t, string(reason.InvalidArgument), decode(t, recorder)["reason"])
			assert.Equal(t, before, core.callCount(), "nothing reaches the core")
		})
	}
}

func TestCampaignReadsAndChanges(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/campaigns?limit=5&cursor=c1"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	page := core.last().msg.(*corev1.ListCampaignsRequest).GetPage()
	assert.Equal(t, int32(5), page.GetPageSize())
	assert.Equal(t, "c1", page.GetPageToken())
	assert.Len(t, decode(t, recorder)["data"], 1)

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/campaigns/cmp_1"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "cmp_1", core.last().msg.(*corev1.GetCampaignRequest).GetId())

	for path, want := range map[string]string{
		"POST /v1/campaigns/cmp_1/pause":  "paused",
		"POST /v1/campaigns/cmp_1/resume": "fanning_out",
		"POST /v1/campaigns/cmp_1/cancel": "canceled",
	} {
		method, route, _ := strings.Cut(path, " ")
		recorder = do(t, api, reqSpec{method: method, path: route})
		require.Equal(t, 200, recorder.Code, path+recorder.Body.String())
		assert.Equal(t, want, decode(t, recorder)["status"], path)
	}
}

func TestUpdateCampaignForwardsOnlyTheGivenFields(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "PATCH", path: "/v1/campaigns/cmp_1", body: `{"name":"Renamed"}`})

	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.UpdateCampaignRequest)
	assert.Equal(t, "cmp_1", req.GetId())
	assert.Equal(t, "Renamed", req.GetName())
	assert.Empty(t, req.GetTemplateSlug())
	assert.Nil(t, req.GetVariables(), "absent variables keep the stored ones")
}

func TestScheduleCampaign(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/campaigns/cmp_1/schedule", body: `{"send_at":"2026-12-20T09:00:00Z"}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, int64(1797757200), core.last().msg.(*corev1.ScheduleCampaignRequest).GetSendTime().GetSeconds())
	assert.Equal(t, "scheduled", decode(t, recorder)["status"])

	recorder = do(t, api, reqSpec{method: "POST", path: "/v1/campaigns/cmp_1/schedule"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Nil(t, core.last().msg.(*corev1.ScheduleCampaignRequest).GetSendTime(), "no send_at means now")

	recorder = do(t, api, reqSpec{method: "POST", path: "/v1/campaigns/cmp_1/schedule", body: `{"send_at":"tomorrow"}`})
	assert.Equal(t, 400, recorder.Code)
}

func TestCampaignEndpointsNeedABearerKey(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, spec := range []reqSpec{
		{method: "GET", path: "/v1/campaigns"},
		{method: "GET", path: "/v1/campaigns/cmp_1"},
		{method: "PATCH", path: "/v1/campaigns/cmp_1", body: `{}`},
		{method: "POST", path: "/v1/campaigns/cmp_1/schedule"},
		{method: "POST", path: "/v1/campaigns/cmp_1/pause"},
		{method: "POST", path: "/v1/campaigns/cmp_1/resume"},
		{method: "POST", path: "/v1/campaigns/cmp_1/cancel"},
		{method: "POST", path: "/v1/campaigns", headers: idem, body: campaignBody},
	} {
		spec.noAuth = true
		recorder := do(t, api, spec)
		assert.Equal(t, 401, recorder.Code, spec.method+" "+spec.path)
	}
	assert.Zero(t, core.callCount())
}

func TestCampaignStateConflictsAreProblems(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.CampaignState, "", nil))

	recorder := do(t, api, reqSpec{method: "POST", path: "/v1/campaigns/cmp_1/resume"})

	require.Equal(t, 409, recorder.Code)
	assert.Equal(t, "CAMPAIGN_STATE_CONFLICT", decode(t, recorder)["reason"])
}
