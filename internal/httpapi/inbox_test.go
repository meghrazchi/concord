package httpapi_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInboundSettingsEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/inbound"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	body := decode(t, recorder)
	assert.Equal(t, "dom_1", body["domain_id"])
	assert.Equal(t, false, body["enabled"])
	assert.Nil(t, body["shard"])
	assert.Nil(t, body["updated_at"])

	recorder = do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1/inbound", headers: idem, body: `{"enabled":true}`})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.UpdateInboundSettingsRequest)
	assert.True(t, req.GetEnabled())
	assert.Equal(t, "k-1", req.GetIdempotencyKey())
	body = decode(t, recorder)
	assert.Equal(t, true, body["enabled"])
	assert.Equal(t, "default", body["shard"])
	assert.Equal(t, "2026-01-02T03:04:05Z", body["updated_at"])

	recorder = do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1/inbound", body: `{"enabled":false}`})
	require.Equal(t, 200, recorder.Code, "the idempotency key is optional")
	assert.False(t, core.last().msg.(*corev1.UpdateInboundSettingsRequest).GetEnabled())
}

func TestMailboxEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{
		method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem,
		body: `{"local_part":"Ana","quota_bytes":1073741824,"owner_user_id":"usr_1"}`,
	})
	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	cr := core.last().msg.(*corev1.CreateMailboxRequest)
	assert.Equal(t, "dom_1", cr.GetDomainId())
	assert.Equal(t, "Ana", cr.GetLocalPart(), "the core canonicalizes")
	assert.Equal(t, int64(1<<30), cr.GetQuotaBytes())
	assert.Equal(t, "usr_1", cr.GetOwnerUserId())
	assert.Equal(t, "k-1", cr.GetIdempotencyKey())
	body := decode(t, recorder)
	assert.Equal(t, "mbx_1", body["id"])
	assert.Equal(t, "ana@example.com", body["address"])
	assert.Equal(t, "provisioning", body["status"])
	assert.Nil(t, body["status_reason"])
	assert.Nil(t, body["owner_user_id"])
	assert.Equal(t, true, body["active"])

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/mailboxes/mbx_1"})
	require.Equal(t, 200, recorder.Code)
	gr := core.last().msg.(*corev1.GetMailboxRequest)
	assert.Equal(t, "mbx_1", gr.GetMailboxId())
	body = decode(t, recorder)
	assert.Equal(t, "failed", body["status"])
	assert.Equal(t, "rejected", body["status_reason"])
	assert.Equal(t, "usr_1", body["owner_user_id"])

	core.next = "c2"
	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/mailboxes?limit=7&cursor=c1"})
	require.Equal(t, 200, recorder.Code)
	lr := core.last().msg.(*corev1.ListMailboxesRequest)
	assert.Equal(t, int32(7), lr.GetPage().GetPageSize())
	assert.Equal(t, "c1", lr.GetPage().GetPageToken())
	assert.Equal(t, "dom_1", lr.GetDomainId())
	body = decode(t, recorder)
	assert.Equal(t, "c2", body["next_cursor"])
	assert.Len(t, body["data"], 1)

	recorder = do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1/mailboxes/mbx_1", headers: idem})
	require.Equal(t, 204, recorder.Code)
	dr := core.last().msg.(*corev1.DeleteMailboxRequest)
	assert.Equal(t, "mbx_1", dr.GetMailboxId())
	assert.Equal(t, "k-1", dr.GetIdempotencyKey())
}

func TestUpdateMailboxForwardsOnlySetFields(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		body                 string
		quota, active, owner bool
		quotaV               int64
		activeV              bool
		ownerV               string
	}{
		"quota only":   {body: `{"quota_bytes":2097152}`, quota: true, quotaV: 2 << 20},
		"active false": {body: `{"active":false}`, active: true},
		"clear owner":  {body: `{"owner_user_id":""}`, owner: true},
		"all": {
			body: `{"quota_bytes":5242880,"active":true,"owner_user_id":"usr_2"}`, quota: true, active: true, owner: true,
			quotaV: 5 << 20, activeV: true, ownerV: "usr_2",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			w := do(t, api, reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: tc.body})
			require.Equal(t, 200, w.Code, w.Body.String())
			req := f.last().msg.(*corev1.UpdateMailboxRequest)
			assert.Equal(t, "mbx_1", req.GetMailboxId())
			assert.Equal(t, tc.quota, req.QuotaBytes != nil)
			assert.Equal(t, tc.active, req.Active != nil)
			assert.Equal(t, tc.owner, req.OwnerUserId != nil)
			assert.Equal(t, tc.quotaV, req.GetQuotaBytes())
			assert.Equal(t, tc.activeV, req.GetActive())
			assert.Equal(t, tc.ownerV, req.GetOwnerUserId())
			assert.Empty(t, req.GetIdempotencyKey())
		})
	}
}

func TestAliasEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{
		method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem,
		body: `{"local_part":"*","targets":["ana@example.com","bo@example.com"]}`,
	})
	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	cr := core.last().msg.(*corev1.CreateAliasRequest)
	assert.Equal(t, "*", cr.GetLocalPart())
	assert.Equal(t, []string{"ana@example.com", "bo@example.com"}, cr.GetTargets())
	m := decode(t, recorder)
	assert.Equal(t, "als_1", m["id"])
	assert.Equal(t, []any{"ana@example.com"}, m["targets"])

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/domains/dom_1/aliases"})
	require.Equal(t, 200, recorder.Code)
	data := decode(t, recorder)["data"].([]any)
	require.Len(t, data, 2)
	assert.Equal(t, []any{}, data[1].(map[string]any)["targets"], "targets is never null")
	assert.Equal(t, int32(50), core.last().msg.(*corev1.ListAliasesRequest).GetPage().GetPageSize())

	recorder = do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1/aliases/als_1"})
	require.Equal(t, 204, recorder.Code)
	assert.Equal(t, "als_1", core.last().msg.(*corev1.DeleteAliasRequest).GetAliasId())
}

func TestInboundRouteEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{
		method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem,
		body: `{"match_pattern":"reply+*","webhook_url":"https://app.example.com/hooks/mail","strip_replies":true}`,
	})
	require.Equal(t, 201, recorder.Code, recorder.Body.String())
	cr := core.last().msg.(*corev1.CreateInboundRouteRequest)
	assert.Equal(t, "reply+*", cr.GetMatchPattern())
	assert.Equal(t, "https://app.example.com/hooks/mail", cr.GetWebhookUrl())
	assert.True(t, cr.GetStripReplies())
	m := decode(t, recorder)
	assert.Equal(t, routeSecretCanary, m["signing_secret"])
	route := m["route"].(map[string]any)
	assert.Equal(t, "rte_1", route["id"])
	assert.Equal(t, true, route["strip_replies"])

	for _, path := range []string{"/v1/domains/dom_1/inbound-routes/rte_1", "/v1/domains/dom_1/inbound-routes"} {
		recorder = do(t, api, reqSpec{method: "GET", path: path})
		require.Equal(t, 200, recorder.Code, path)
		assert.NotContains(t, recorder.Body.String(), routeSecretCanary, "the secret is only in the create response")
		assert.NotContains(t, recorder.Body.String(), "signing_secret")
	}
	assert.Equal(t, "rte_1", core.calls[1].msg.(*corev1.GetInboundRouteRequest).GetRouteId())

	recorder = do(t, api, reqSpec{method: "DELETE", path: "/v1/domains/dom_1/inbound-routes/rte_1"})
	require.Equal(t, 204, recorder.Code)
	assert.Equal(t, "rte_1", core.last().msg.(*corev1.DeleteInboundRouteRequest).GetRouteId())
}

func TestInboxValidation(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return strings.Repeat("a", n) }
	targets := `"` + strings.Repeat(`a@example.com","`, 20) + `z@example.com"`
	cases := map[string]struct {
		spec  reqSpec
		field string
	}{
		"mailbox no key":       {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", body: `{"local_part":"a"}`}, "Idempotency-Key"},
		"mailbox no local":     {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{}`}, "local_part"},
		"mailbox long local":   {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"` + long(65) + `"}`}, "local_part"},
		"mailbox space":        {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"a b"}`}, "local_part"},
		"mailbox neg quota":    {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"a","quota_bytes":-1}`}, "quota_bytes"},
		"mailbox bad owner":    {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"a","owner_user_id":"u 1"}`}, "owner_user_id"},
		"mailbox unknown":      {reqSpec{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"a","password":"x"}`}, ""},
		"update empty":         {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: `{}`}, ""},
		"update zero quota":    {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: `{"quota_bytes":0}`}, "quota_bytes"},
		"update bad owner":     {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: `{"owner_user_id":"` + long(129) + `"}`}, "owner_user_id"},
		"update bad key":       {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", headers: map[string]string{"Idempotency-Key": "a b"}, body: `{"active":true}`}, "Idempotency-Key"},
		"inbound no enabled":   {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/inbound", body: `{}`}, "enabled"},
		"inbound wrong type":   {reqSpec{method: "PATCH", path: "/v1/domains/dom_1/inbound", body: `{"enabled":"yes"}`}, ""},
		"alias no key":         {reqSpec{method: "POST", path: "/v1/domains/dom_1/aliases", body: `{"local_part":"a","targets":["b@example.com"]}`}, "Idempotency-Key"},
		"alias no targets":     {reqSpec{method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem, body: `{"local_part":"a","targets":[]}`}, "targets"},
		"alias many targets":   {reqSpec{method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem, body: `{"local_part":"a","targets":[` + targets + `]}`}, "targets"},
		"alias long target":    {reqSpec{method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem, body: `{"local_part":"a","targets":["` + long(255) + `"]}`}, "targets"},
		"alias empty local":    {reqSpec{method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem, body: `{"local_part":"","targets":["b@example.com"]}`}, "local_part"},
		"route no key":         {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", body: `{"match_pattern":"a","webhook_url":"https://x.example"}`}, "Idempotency-Key"},
		"route no pattern":     {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"webhook_url":"https://x.example"}`}, "match_pattern"},
		"route long pattern":   {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"match_pattern":"` + long(65) + `","webhook_url":"https://x.example"}`}, "match_pattern"},
		"route no url":         {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"match_pattern":"a"}`}, "webhook_url"},
		"route long url":       {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"match_pattern":"a","webhook_url":"https://x.example/` + long(2048) + `"}`}, "webhook_url"},
		"route url whitespace": {reqSpec{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"match_pattern":"a","webhook_url":"https://x.example/a b"}`}, "webhook_url"},
		"long sub id":          {reqSpec{method: "GET", path: "/v1/domains/dom_1/mailboxes/" + long(129)}, "mailbox_id"},
		"long route id":        {reqSpec{method: "DELETE", path: "/v1/domains/dom_1/inbound-routes/" + long(129)}, "route_id"},
		"long alias id":        {reqSpec{method: "DELETE", path: "/v1/domains/dom_1/aliases/" + long(129)}, "alias_id"},
		"long domain id":       {reqSpec{method: "GET", path: "/v1/domains/" + long(129) + "/mailboxes/mbx_1"}, "id"},
		"bad limit":            {reqSpec{method: "GET", path: "/v1/domains/dom_1/aliases?limit=101"}, "limit"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			w := do(t, api, tc.spec)
			require.Equal(t, 400, w.Code, w.Body.String())
			p := decode(t, w)
			assert.Equal(t, "INVALID_ARGUMENT", p["reason"])
			if tc.field != "" {
				assert.Equal(t, tc.field, p["field"])
			}
			assert.Zero(t, f.callCount())
		})
	}
}

func TestInboxCoreErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		err    error
		status int
		reason string
	}{
		"scope":        {reason.Errorf(reason.UnauthorizedScope, "inbox:write is required"), 403, "UNAUTHORIZED_SCOPE"},
		"not found":    {reason.Errorf(reason.NotFound, "no such domain"), 404, "NOT_FOUND"},
		"conflict":     {reason.Errorf(reason.AlreadyExists, "address taken"), 409, "ALREADY_EXISTS"},
		"not verified": {reason.Errorf(reason.DomainNotVerified, "verify first"), 0, "DOMAIN_NOT_VERIFIED"},
	}
	specs := []reqSpec{
		{method: "PATCH", path: "/v1/domains/dom_1/inbound", body: `{"enabled":true}`},
		{method: "POST", path: "/v1/domains/dom_1/mailboxes", headers: idem, body: `{"local_part":"a"}`},
		{method: "POST", path: "/v1/domains/dom_1/aliases", headers: idem, body: `{"local_part":"a","targets":["b@example.com"]}`},
		{method: "POST", path: "/v1/domains/dom_1/inbound-routes", headers: idem, body: `{"match_pattern":"a","webhook_url":"https://x.example"}`},
		{method: "GET", path: "/v1/domains/dom_1/inbound-routes/rte_1"},
		{method: "PATCH", path: "/v1/domains/dom_1/mailboxes/mbx_1", body: `{"active":false}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api, f := newAPI(t, nil)
			f.setFail(tc.err)
			for _, s := range specs {
				w := do(t, api, s)
				if tc.status != 0 {
					assert.Equal(t, tc.status, w.Code, s.path)
				} else {
					assert.GreaterOrEqual(t, w.Code, 400, s.path)
				}
				assert.Equal(t, tc.reason, decode(t, w)["reason"], s.path)
			}
		})
	}
}

func TestSearchMailEndpoint(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/mail/search?q=from%3Abo+hello&limit=2"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	req := core.last().msg.(*corev1.SearchMailRequest)
	assert.Equal(t, "from:bo hello", req.GetQuery())
	assert.Equal(t, int32(2), req.GetPage().GetPageSize())
	assert.Equal(t, "Bearer "+testKey, core.last().auth, "the credential is the caller's; the core derives the scope")
	body := decode(t, recorder)
	assert.Equal(t, "cursor-2", body["next_cursor"])
	assert.InDelta(t, 3, body["estimated_total"], 0)
	hits := body["data"].([]any)
	require.Len(t, hits, 2)
	hit := hits[0].(map[string]any)
	assert.Equal(t, "mbx_1", hit["mailbox_id"])
	assert.Equal(t, "hello", hit["subject"])
	assert.Equal(t, "2026-01-02T03:04:05Z", hit["received_at"])
	assert.Nil(t, hit["thread_id"])
	assert.NotContains(t, hit, "text", "bodies are never returned")

	recorder = do(t, api, reqSpec{method: "GET", path: "/v1/mail/search?q=from%3Abo+hello&limit=2&cursor=cursor-2"})
	require.Equal(t, 200, recorder.Code, recorder.Body.String())
	assert.Equal(t, "cursor-2", core.last().msg.(*corev1.SearchMailRequest).GetPage().GetPageToken())
	body = decode(t, recorder)
	assert.Nil(t, body["next_cursor"], "the last page has no cursor")
	assert.Len(t, body["data"], 1)
}

func TestSearchMailInvalidQueryIsAProblem(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.NewError(reason.InvalidArgument, "invalid query: unknown field \"foo\" (at byte 0)", map[string]string{"field": "query"}))
	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/mail/search?q=foo%3Abar"})
	require.Equal(t, 400, recorder.Code, recorder.Body.String())
	assert.Equal(t, "application/problem+json", recorder.Header().Get("Content-Type"))
	problem := decode(t, recorder)
	assert.Equal(t, "INVALID_ARGUMENT", problem["reason"])
	assert.Equal(t, "query", problem["field"])
	assert.Contains(t, problem["detail"], "unknown field")
}

func TestSearchMailBackendDownIsUnavailable(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	core.setFail(reason.Errorf(reason.Unavailable, ""))
	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/mail/search?q=a"})
	assert.Equal(t, 503, recorder.Code, recorder.Body.String())
	assert.Equal(t, "UNAVAILABLE", decode(t, recorder)["reason"])
}

func TestSearchMailRejectsBadParameters(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for name, path := range map[string]string{
		"limit too large":    "/v1/mail/search?limit=101",
		"limit not a number": "/v1/mail/search?limit=x",
		"query too long":     "/v1/mail/search?q=" + strings.Repeat("a", 4097),
		"cursor too long":    "/v1/mail/search?cursor=" + strings.Repeat("a", 5000),
	} {
		recorder := do(t, api, reqSpec{method: "GET", path: path})
		assert.Equal(t, 400, recorder.Code, name)
		assert.Equal(t, "INVALID_ARGUMENT", decode(t, recorder)["reason"], name)
	}
	assert.Zero(t, core.callCount(), "bad input never reaches the core")

	recorder := do(t, api, reqSpec{method: "GET", path: "/v1/mail/search", noAuth: true})
	assert.Equal(t, 401, recorder.Code)
	assert.Zero(t, core.callCount())
}
