package httpapi_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const templateBody = `{"slug":"receipt","name":"Receipt","subject":"Order {{ id }}","html":"<p>{{ id }}</p>","publish":true}`

func TestTemplateEndpoints(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		spec   reqSpec
		status int
		method string // expected core RPC
		check  func(t *testing.T, body map[string]any, core *fakeCore)
	}{
		{
			name: "upsert", status: 201, method: "UpsertTemplate",
			spec: reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: templateBody},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.UpsertTemplateRequest)
				assert.Equal(t, "receipt", req.GetSlug())
				assert.Equal(t, "<p>{{ id }}</p>", req.GetHtml())
				assert.True(t, req.GetPublish())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
				assert.Equal(t, corev1.Stream_STREAM_UNSPECIFIED, req.GetStream())
				template := body["template"].(map[string]any)
				assert.Equal(t, "tpl_1", template["id"])
				assert.Equal(t, "transactional", template["stream"])
				assert.InDelta(t, 2, template["active_version"], 0)
				version := body["version"].(map[string]any)
				assert.Equal(t, []any{"id"}, version["required_variables"])
				assert.InDelta(t, 1.5, body["lint"].(map[string]any)["score"], 0)
			},
		},
		{
			name: "list", status: 200, method: "ListTemplates",
			spec: reqSpec{method: "GET", path: "/v1/templates?limit=7&cursor=c9"},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.ListTemplatesRequest)
				assert.Equal(t, int32(7), req.GetPage().GetPageSize())
				assert.Equal(t, "c9", req.GetPage().GetPageToken())
				require.Len(t, body["data"].([]any), 1)
			},
		},
		{
			name: "get with a version", status: 200, method: "GetTemplate",
			spec: reqSpec{method: "GET", path: "/v1/templates/tpl_1?version=2"},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.GetTemplateRequest)
				assert.Equal(t, "tpl_1", req.GetTemplateId())
				assert.Equal(t, int32(2), req.GetVersion())
				assert.Equal(t, "<p>{{ id }}</p>", body["version"].(map[string]any)["html"])
			},
		},
		{
			name: "get a template without versions", status: 200, method: "GetTemplate",
			spec: reqSpec{method: "GET", path: "/v1/templates/tpl_empty"},
			check: func(t *testing.T, body map[string]any, _ *fakeCore) {
				t.Helper()
				assert.Nil(t, body["version"])
			},
		},
		{
			name: "delete", status: 204, method: "DeleteTemplate",
			spec: reqSpec{method: "DELETE", path: "/v1/templates/tpl_1", headers: idem},
			check: func(t *testing.T, _ map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.DeleteTemplateRequest)
				assert.Equal(t, "tpl_1", req.GetTemplateId())
				assert.Equal(t, "k-1", req.GetIdempotencyKey())
			},
		},
		{
			name: "list versions", status: 200, method: "ListTemplateVersions",
			spec: reqSpec{method: "GET", path: "/v1/templates/tpl_1/versions"},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				assert.Equal(t, "tpl_1", core.last().msg.(*corev1.ListTemplateVersionsRequest).GetTemplateId())
				data := body["data"].([]any)
				require.Len(t, data, 2)
				assert.Equal(t, []any{}, data[1].(map[string]any)["required_variables"])
			},
		},
		{
			name: "preview", status: 200, method: "PreviewTemplate",
			spec: reqSpec{method: "POST", path: "/v1/templates/tpl_1/preview", body: `{"version":2,"variables":{"name":"Ana","n":3}}`},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.PreviewTemplateRequest)
				assert.Equal(t, int32(2), req.GetVersion())
				assert.Equal(t, "Ana", req.GetVariables().AsMap()["name"])
				assert.Equal(t, []any{"id"}, body["missing_variables"])
				assert.Equal(t, "pass", body["lint"].(map[string]any)["verdict"])
			},
		},
		{
			name: "validate", status: 200, method: "ValidateTemplate",
			spec: reqSpec{method: "POST", path: "/v1/templates/validate", body: `{"stream":"marketing","subject":"Hi","mjml":"<mjml></mjml>"}`},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.ValidateTemplateRequest)
				assert.Equal(t, corev1.Stream_STREAM_MARKETING, req.GetStream())
				assert.Equal(t, "<mjml></mjml>", req.GetMjml())
				assert.Nil(t, body["lint"])
				assert.Equal(t, []any{}, body["missing_variables"])
			},
		},
		{
			name: "publish", status: 200, method: "PublishVersion",
			spec: reqSpec{method: "POST", path: "/v1/templates/tpl_1/versions/2/publish", headers: idem},
			check: func(t *testing.T, body map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.PublishVersionRequest)
				assert.Equal(t, "tpl_1", req.GetTemplateId())
				assert.Equal(t, int32(2), req.GetVersion())
				assert.Equal(t, "tpl_1", body["template"].(map[string]any)["id"])
			},
		},
		{
			name: "send with a template", status: 202, method: "SendMessage",
			spec: reqSpec{method: "POST", path: "/v1/send/transactional", headers: idem, body: `{"from":"a@example.com","to":["ok@example.org"],"template_slug":"receipt","variables":{"id":"1042"}}`},
			check: func(t *testing.T, _ map[string]any, core *fakeCore) {
				t.Helper()
				req := core.last().msg.(*corev1.SendMessageRequest)
				assert.Equal(t, "receipt", req.GetTemplateSlug())
				assert.Equal(t, "1042", req.GetVariables().AsMap()["id"])
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			w := do(t, api, tc.spec)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, tc.method, core.last().method)
			assert.Equal(t, "Bearer "+testKey, core.last().auth)
			var body map[string]any
			if tc.status != 204 {
				body = decode(t, w)
			}
			tc.check(t, body, core)
		})
	}
}

func TestTemplateRequestsAreValidatedBeforeTheCore(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		spec  reqSpec
		field string
	}{
		{"upsert without a key", reqSpec{method: "POST", path: "/v1/templates", body: templateBody}, "Idempotency-Key"},
		{"upsert with a bad stream", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","name":"A","stream":"bulk","subject":"S","html":"x"}`}, "stream"},
		{"upsert without a slug", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"name":"A","subject":"S","html":"x"}`}, "slug"},
		{"upsert without a name", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","subject":"S","html":"x"}`}, "name"},
		{"upsert without a subject", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","name":"A","html":"x"}`}, "subject"},
		{"upsert with both mjml and html", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","name":"A","subject":"S","html":"x","mjml":"y"}`}, "mjml"},
		{"upsert with neither mjml nor html", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","name":"A","subject":"S"}`}, "mjml"},
		{"upsert with an unknown field", reqSpec{method: "POST", path: "/v1/templates", headers: idem, body: `{"slug":"a","name":"A","subject":"S","html":"x","extra":1}`}, ""},
		{"validate with a bad stream", reqSpec{method: "POST", path: "/v1/templates/validate", body: `{"stream":"bulk","subject":"S","html":"x"}`}, "stream"},
		{"validate without a source", reqSpec{method: "POST", path: "/v1/templates/validate", body: `{"subject":"S"}`}, "mjml"},
		{"get with a bad version", reqSpec{method: "GET", path: "/v1/templates/tpl_1?version=0"}, "version"},
		{"preview with a negative version", reqSpec{method: "POST", path: "/v1/templates/tpl_1/preview", body: `{"version":-1}`}, "version"},
		{"publish with a bad version", reqSpec{method: "POST", path: "/v1/templates/tpl_1/versions/x/publish", headers: idem}, "version"},
		{"publish without a key", reqSpec{method: "POST", path: "/v1/templates/tpl_1/versions/1/publish"}, "Idempotency-Key"},
		{"list with a bad limit", reqSpec{method: "GET", path: "/v1/templates?limit=0"}, "limit"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			w := do(t, api, tc.spec)
			require.Equal(t, 400, w.Code, w.Body.String())
			problem := decode(t, w)
			assert.Equal(t, "INVALID_ARGUMENT", problem["reason"])
			if tc.field != "" {
				assert.Equal(t, tc.field, problem["field"])
			}
			assert.Zero(t, core.callCount(), "the core is not called")
		})
	}
}

func TestTemplateEndpointsRequireAKey(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, spec := range []reqSpec{
		{method: "GET", path: "/v1/templates"},
		{method: "POST", path: "/v1/templates", headers: idem, body: templateBody},
		{method: "GET", path: "/v1/templates/tpl_1"},
		{method: "DELETE", path: "/v1/templates/tpl_1"},
		{method: "GET", path: "/v1/templates/tpl_1/versions"},
		{method: "POST", path: "/v1/templates/tpl_1/preview", body: `{}`},
		{method: "POST", path: "/v1/templates/validate", body: `{}`},
		{method: "POST", path: "/v1/templates/tpl_1/versions/1/publish", headers: idem},
	} {
		spec.noAuth = true
		assert.Equal(t, 401, do(t, api, spec).Code, spec.method+" "+spec.path)
	}
	assert.Zero(t, core.callCount())
}

func TestTemplateErrorsKeepTheirReason(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		reason reason.Reason
		status int
	}{
		{"invalid", reason.TemplateInvalid, 422},
		{"missing variable", reason.TemplateVariableMissing, 422},
		{"not found", reason.TemplateNotFound, 404},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			api, core := newAPI(t, nil)
			core.setFail(reason.NewError(tc.reason, "template problem", nil))
			w := do(t, api, reqSpec{method: "POST", path: "/v1/templates/validate", body: `{"subject":"S","html":"x"}`})
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Equal(t, string(tc.reason), decode(t, w)["reason"])
		})
	}
}

func TestTemplateVariablesMustBeJSONValues(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	w := do(t, api, reqSpec{method: "POST", path: "/v1/templates/tpl_1/preview", body: `{"variables":[1,2]}`})
	require.Equal(t, 400, w.Code)
	assert.Zero(t, core.callCount())
}
