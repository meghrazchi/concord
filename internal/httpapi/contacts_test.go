package httpapi_test

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/httpapi"
)

const upsertBody = `{"email":"ada@example.com","attributes":{"plan":"pro"},"timezone":"Europe/Berlin",` +
	`"consent":{"source":"signup_form","at":"2026-01-02T03:04:05Z","ip":"203.0.113.7"},"provenance":"known","status":"subscribed"}`

func TestUpsertContact(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	res := do(t, api, reqSpec{method: "POST", path: "/v1/contacts", body: upsertBody, headers: map[string]string{"Idempotency-Key": "k1"}})
	require.Equal(t, 201, res.Code, res.Body.String())
	got := decode(t, res)
	assert.Equal(t, "ctc_1", got["id"])
	assert.Equal(t, "pending", got["status"])
	assert.Equal(t, map[string]any{"plan": "pro"}, got["attributes"])
	assert.Equal(t, map[string]any{"source": "signup_form", "at": "2026-01-02T03:04:05Z", "ip": "203.0.113.7"}, got["consent"])
	assert.Nil(t, got["double_opt_in_at"])

	msg, isUpsert := core.last().msg.(*corev1.UpsertContactRequest)
	require.True(t, isUpsert)
	assert.Equal(t, "k1", msg.GetIdempotencyKey())
	assert.Equal(t, corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN, msg.GetProvenance())
	assert.Equal(t, corev1.ContactStatus_CONTACT_STATUS_SUBSCRIBED, msg.GetStatus())
	assert.Equal(t, "signup_form", msg.GetConsent().GetSource())
	assert.Equal(t, "pro", msg.GetAttributes().AsMap()["plan"])

	res = do(t, api, reqSpec{method: "POST", path: "/v1/contacts", body: strings.Replace(upsertBody, "ada@", "again@", 1)})
	assert.Equal(t, 200, res.Code, "an update is 200")
}

func TestUpsertContactValidation(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	tests := []struct{ name, body string }{
		{"no body", ``},
		{"bad email", strings.Replace(upsertBody, "ada@example.com", "nope", 1)},
		{"bad provenance", strings.Replace(upsertBody, `"known"`, `"maybe"`, 1)},
		{"bad status", strings.Replace(upsertBody, `"subscribed"`, `"vip"`, 1)},
		{"consent time not RFC 3339", strings.Replace(upsertBody, "2026-01-02T03:04:05Z", "yesterday", 1)},
		{"unknown field", strings.Replace(upsertBody, `"email"`, `"mail"`, 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			res := do(t, api, reqSpec{method: "POST", path: "/v1/contacts", body: tt.body})
			assert.Equal(t, 400, res.Code, res.Body.String())
			assert.Equal(t, "INVALID_ARGUMENT", decode(t, res)["reason"])
		})
	}
	assert.Zero(t, core.callCount(), "validation never reaches the core")
}

func TestContactReads(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	res := do(t, api, reqSpec{method: "GET", path: "/v1/contacts?status=pending&audience_id=aun_1&limit=5"})
	require.Equal(t, 200, res.Code)
	got := decode(t, res)
	assert.Len(t, got["data"], 1)
	assert.Equal(t, "next", got["next_cursor"])
	list, isList := core.last().msg.(*corev1.ListContactsRequest)
	require.True(t, isList)
	assert.Equal(t, corev1.ContactStatus_CONTACT_STATUS_PENDING, list.GetStatus())
	assert.Equal(t, "aun_1", list.GetAudienceId())
	assert.Equal(t, int32(5), list.GetPage().GetPageSize())

	assert.Equal(t, 400, do(t, api, reqSpec{method: "GET", path: "/v1/contacts?status=vip"}).Code)

	res = do(t, api, reqSpec{method: "GET", path: "/v1/contacts/ctc_1"})
	require.Equal(t, 200, res.Code)
	assert.Equal(t, "ada@example.com", decode(t, res)["email"])
	assert.Equal(t, 204, do(t, api, reqSpec{method: "DELETE", path: "/v1/contacts/ctc_1"}).Code)

	res = do(t, api, reqSpec{method: "POST", path: "/v1/contacts/ctc_1/confirmation-token"})
	require.Equal(t, 201, res.Code)
	assert.Equal(t, "tok", decode(t, res)["token"])
}

func TestRequestContactConfirmation(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	res := do(t, api, reqSpec{
		method: "POST", path: "/v1/contacts/ctc_1/confirmation", body: `{"from":"News <news@acme.example>","template_slug":"optin"}`,
		headers: map[string]string{"Idempotency-Key": "conf-1"},
	})
	require.Equal(t, 202, res.Code, res.Body.String())
	assert.Equal(t, "msg_1", decode(t, res)["message_id"])
	sent, isRequest := core.last().msg.(*corev1.RequestConfirmationRequest)
	require.True(t, isRequest)
	assert.Equal(t, "ctc_1", sent.GetContactId())
	assert.Equal(t, "News <news@acme.example>", sent.GetFrom())
	assert.Equal(t, "optin", sent.GetTemplateSlug())
	assert.Equal(t, "conf-1", sent.GetIdempotencyKey())

	calls := core.callCount()
	missingKey := do(t, api, reqSpec{method: "POST", path: "/v1/contacts/ctc_1/confirmation", body: `{"from":"a@acme.example"}`})
	assert.Equal(t, 400, missingKey.Code, "sending needs an Idempotency-Key")
	unknownField := do(t, api, reqSpec{
		method: "POST", path: "/v1/contacts/ctc_1/confirmation", body: `{"to":"x@example.com"}`, headers: map[string]string{"Idempotency-Key": "conf-2"},
	})
	assert.Equal(t, 400, unknownField.Code)
	assert.Equal(t, calls, core.callCount(), "validation never reaches the core")
}

func TestExportAndEraseContact(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	res := do(t, api, reqSpec{method: "POST", path: "/v1/contacts/ctc_1/export"})
	require.Equal(t, 200, res.Code, res.Body.String())
	exported, isMap := decode(t, res)["contact"].(map[string]any)
	require.True(t, isMap)
	assert.Equal(t, "ada@example.com", exported["email"])

	res = do(t, api, reqSpec{method: "POST", path: "/v1/contacts/ctc_1/erase", headers: map[string]string{"Idempotency-Key": "erase-1"}})
	assert.Equal(t, 204, res.Code, res.Body.String())
	erased, isErase := core.last().msg.(*corev1.EraseContactRequest)
	require.True(t, isErase)
	assert.Equal(t, "ctc_1", erased.GetContactId())
	assert.Equal(t, "erase-1", erased.GetIdempotencyKey())
}

func TestImportContacts(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	file := "email,consent_source,consent_at\nada@example.com,import,2026-01-01\n"
	res := do(t, api, reqSpec{
		method: "POST", path: "/v1/contacts:import?provenance=known", body: file,
		headers: map[string]string{"Content-Type": "text/csv", "Idempotency-Key": "imp-1"},
	})
	require.Equal(t, 202, res.Code, res.Body.String())
	assert.Equal(t, "/v1/contacts/imports/cij_1", res.Header().Get("Location"))
	got := decode(t, res)
	assert.Equal(t, "queued", got["status"])
	assert.Equal(t, "known", got["provenance"])
	assert.Equal(t, []any{map[string]any{"row": float64(3), "field": "email", "code": "invalid_email"}}, got["errors"])
	sent, isImport := core.last().msg.(*corev1.ImportContactsRequest)
	require.True(t, isImport)
	assert.Equal(t, file, string(sent.GetCsv()))
	assert.Equal(t, "imp-1", sent.GetIdempotencyKey())
	assert.Equal(t, corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN, sent.GetProvenance())

	assert.Equal(t, 400, do(t, api, reqSpec{method: "POST", path: "/v1/contacts:import?provenance=sure", body: file}).Code)

	res = do(t, api, reqSpec{method: "GET", path: "/v1/contacts/imports/cij_1"})
	require.Equal(t, 200, res.Code)
	assert.Equal(t, "cij_1", decode(t, res)["id"])
}

func TestImportBodyLimitIsRaisedForTheImportPathOnly(t *testing.T) {
	t.Parallel()
	api, _ := newAPI(t, nil)
	big := strings.Repeat("a", httpapi.DefaultMaxBodyBytes+1024)
	res := do(t, api, reqSpec{method: "POST", path: "/v1/contacts:import", body: "email,consent_source,consent_at\n" + big})
	assert.Equal(t, 202, res.Code, "a file larger than the default JSON limit is accepted on the import path")

	res = do(t, api, reqSpec{method: "POST", path: "/v1/contacts", body: `{"email":"` + big + `"}`})
	assert.Equal(t, 413, res.Code, "every other path keeps the default limit")

	huge := strings.Repeat("a", httpapi.MaxContactImportBytes+1)
	res = do(t, api, reqSpec{method: "POST", path: "/v1/contacts:import", body: huge})
	assert.Equal(t, 413, res.Code)
	assert.Equal(t, "MESSAGE_TOO_LARGE", decode(t, res)["reason"])
}

func TestAudienceEndpoints(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	filter := `{"field":"status","op":"eq","value":"subscribed"}`
	res := do(t, api, reqSpec{method: "POST", path: "/v1/audiences", body: `{"name":"Subscribers","kind":"segment","filter":` + filter + `}`})
	require.Equal(t, 201, res.Code, res.Body.String())
	got := decode(t, res)
	assert.Equal(t, "segment", got["kind"])
	assert.Equal(t, map[string]any{"field": "status", "op": "eq", "value": "subscribed"}, got["filter"])
	created, isUpsert := core.last().msg.(*corev1.UpsertAudienceRequest)
	require.True(t, isUpsert)
	assert.Empty(t, created.GetAudienceId())
	assert.Equal(t, "subscribed", created.GetFilter().AsMap()["value"])

	assert.Equal(t, 400, do(t, api, reqSpec{method: "POST", path: "/v1/audiences", body: `{"name":"x","kind":"dynamic"}`}).Code)

	res = do(t, api, reqSpec{method: "PATCH", path: "/v1/audiences/aun_1", body: `{"name":"Everyone","filter":` + filter + `}`})
	require.Equal(t, 200, res.Code, res.Body.String())
	updated, isUpdate := core.last().msg.(*corev1.UpsertAudienceRequest)
	require.True(t, isUpdate)
	assert.Equal(t, "aun_1", updated.GetAudienceId())
	assert.Equal(t, corev1.AudienceKind_AUDIENCE_KIND_SEGMENT, updated.GetKind(), "the kind is read from the stored audience")

	assert.Equal(t, 200, do(t, api, reqSpec{method: "GET", path: "/v1/audiences"}).Code)
	assert.Equal(t, 200, do(t, api, reqSpec{method: "GET", path: "/v1/audiences/aun_1"}).Code)
	assert.Equal(t, 204, do(t, api, reqSpec{method: "DELETE", path: "/v1/audiences/aun_1"}).Code)

	res = do(t, api, reqSpec{method: "POST", path: "/v1/audiences/aun_1/members", body: `{"contact_ids":["ctc_1","ctc_2"]}`})
	require.Equal(t, 200, res.Code)
	assert.InDelta(t, 2, decode(t, res)["added"], 0)
	res = do(t, api, reqSpec{method: "POST", path: "/v1/audiences/aun_1/members/remove", body: `{"contact_ids":["ctc_1"]}`})
	require.Equal(t, 200, res.Code)
	assert.InDelta(t, 1, decode(t, res)["removed"], 0)

	res = do(t, api, reqSpec{method: "POST", path: "/v1/audiences/preview", body: `{"filter":` + filter + `}`})
	require.Equal(t, 200, res.Code)
	preview := decode(t, res)
	assert.InDelta(t, 42, preview["count"], 0)
	assert.Len(t, preview["sample"], 1)
}

func TestContactEndpointsNeedAuthAndMapCoreErrors(t *testing.T) {
	t.Parallel()
	api, core := newAPI(t, nil)
	for _, route := range []struct{ method, path string }{
		{"GET", "/v1/contacts"}, {"GET", "/v1/contacts/ctc_1"}, {"POST", "/v1/contacts:import"}, {"GET", "/v1/audiences"},
	} {
		res := do(t, api, reqSpec{method: route.method, path: route.path, noAuth: true})
		assert.Equal(t, 401, res.Code, route.method+" "+route.path)
	}
	assert.Zero(t, core.callCount())

	core.setFail(connect.NewError(connect.CodeNotFound, nil))
	assert.Equal(t, 404, do(t, api, reqSpec{method: "GET", path: "/v1/contacts/ctc_missing"}).Code)
	assert.Equal(t, 404, do(t, api, reqSpec{method: "GET", path: "/v1/contacts/imports/cij_missing"}).Code)
}
