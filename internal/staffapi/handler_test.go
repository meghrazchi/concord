package staffapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
	"github.com/meghrazchi/concord/internal/staffapi"
)

const consoleOrigin = "https://staff.concord.test"

// Fixture secrets: 40 repeated characters, never real values.
var (
	ingressToken = strings.Repeat("i", 40)
	adminToken   = strings.Repeat("a", 40)
	sessionKey   = strings.Repeat("s", 40)
)

// roster has one member per role; the subject is "<role>@corp.test".
const rosterJSON = `{"staff":[
 {"id":"stf-support","subject":"support@corp.test","role":"support"},
 {"id":"stf-abuse","subject":"abuse@corp.test","role":"abuse"},
 {"id":"stf-sre","subject":"sre@corp.test","role":"sre"},
 {"id":"stf-admin","subject":"admin@corp.test","role":"admin"}]}`

type env struct {
	t       *testing.T
	handler *staffapi.Handler
	core    *stafftest.FakeAdmin
	cookies map[string]*http.Cookie
	csrf    map[string]string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	roster, err := staff.ParseRoster([]byte(rosterJSON))
	require.NoError(t, err)
	identity, err := staff.NewIdentity(staff.IdentityConfig{IngressToken: ingressToken, Roster: roster})
	require.NoError(t, err)
	sessions, err := staff.NewSessionCodec([]byte(sessionKey), time.Hour, nil)
	require.NoError(t, err)
	core := &stafftest.FakeAdmin{}
	admin, err := staff.NewAdmin(core, adminToken, nil)
	require.NoError(t, err)
	handler, err := staffapi.New(staffapi.Options{Admin: admin, Identity: identity, Roster: roster, Sessions: sessions, Origin: consoleOrigin})
	require.NoError(t, err)
	return &env{t: t, handler: handler, core: core, cookies: map[string]*http.Cookie{}, csrf: map[string]string{}}
}

type request struct {
	role     string // roster role; "" sends no identity
	method   string
	path     string
	body     string
	noOrigin bool
	badToken bool
	csrf     *string // nil uses the session's token
	cookie   *http.Cookie
	noCookie bool
}

func (rig *env) do(spec request) *httptest.ResponseRecorder {
	rig.t.Helper()
	req := httptest.NewRequestWithContext(rig.t.Context(), spec.method, staffapi.Prefix+spec.path, strings.NewReader(spec.body))
	if spec.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if spec.role != "" {
		req.Header.Set(staff.DefaultSubjectHeader, spec.role+"@corp.test")
		token := ingressToken
		if spec.badToken {
			token = "wrong"
		}
		req.Header.Set(staff.DefaultIngressHeader, token)
	}
	if spec.method != http.MethodGet && !spec.noOrigin {
		req.Header.Set("Origin", consoleOrigin)
	}
	if spec.cookie != nil {
		req.AddCookie(spec.cookie)
	} else if cookie := rig.cookies[spec.role]; cookie != nil && !spec.noCookie {
		req.AddCookie(cookie)
	}
	if spec.csrf != nil {
		req.Header.Set(staffapi.CSRFHeader, *spec.csrf)
	} else if token := rig.csrf[spec.role]; token != "" {
		req.Header.Set(staffapi.CSRFHeader, token)
	}
	rec := httptest.NewRecorder()
	rig.handler.ServeHTTP(rec, req)
	return rec
}

// signIn creates the session of a role's member and remembers its cookie and token.
func (rig *env) signIn(role string) {
	rig.t.Helper()
	rec := rig.do(request{role: role, method: "POST", path: "/session"})
	require.Equal(rig.t, http.StatusCreated, rec.Code, rec.Body.String())
	var view struct {
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(rig.t, json.Unmarshal(rec.Body.Bytes(), &view))
	cookies := rec.Result().Cookies()
	require.Len(rig.t, cookies, 1)
	rig.cookies[role], rig.csrf[role] = cookies[0], view.CSRFToken
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return out
}

func reasonOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
	reasonCode, _ := decode(t, rec)["reason"].(string)
	return reasonCode
}

func TestGatesFailClosed(t *testing.T) {
	t.Parallel()
	wrongCSRF := "not-the-token"
	forgedCookie := &http.Cookie{Name: staff.SessionCookieName, Value: "eyJzaWQiOiJzdGYtYWRtaW4ifQ.forged"}
	tests := []struct {
		name       string
		request    request
		wantStatus int
		wantReason string
	}{
		{"no identity", request{method: "GET", path: "/session"}, 401, "UNAUTHENTICATED"},
		{"wrong ingress secret", request{role: "admin", badToken: true, method: "GET", path: "/session"}, 401, "UNAUTHENTICATED"},
		{"no session cookie", request{role: "admin", noCookie: true, method: "GET", path: "/organizations/org_a/credits"}, 401, "UNAUTHENTICATED"},
		{"forged session cookie", request{role: "admin", cookie: forgedCookie, method: "GET", path: "/organizations/org_a/credits"}, 401, "UNAUTHENTICATED"},
		{"missing origin on write", request{role: "admin", noOrigin: true, method: "POST", path: "/organizations/org_a/resume", body: "{}"}, 403, "UNAUTHORIZED_SCOPE"},
		{"wrong csrf token", request{role: "admin", csrf: &wrongCSRF, method: "POST", path: "/organizations/org_a/resume", body: "{}"}, 403, "UNAUTHORIZED_SCOPE"},
		{"empty csrf token", request{role: "admin", csrf: new(string), method: "POST", path: "/organizations/org_a/resume", body: "{}"}, 403, "UNAUTHORIZED_SCOPE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rig := newEnv(t)
			rig.signIn("admin")
			rec := rig.do(tt.request)
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantReason, reasonOf(t, rec))
			assert.Empty(t, rig.core.Calls(), "a refused request never reaches the core")
		})
	}
}

func TestUnknownSubjectIsForbidden(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	req := httptest.NewRequestWithContext(t.Context(), "GET", staffapi.Prefix+"/session", http.NoBody)
	req.Header.Set(staff.DefaultSubjectHeader, "stranger@corp.test")
	req.Header.Set(staff.DefaultIngressHeader, ingressToken)
	rec := httptest.NewRecorder()
	rig.handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestSessionOfAnotherMemberIsRefused(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	rig.signIn("support")
	// The support member's cookie presented with the admin's identity.
	rec := rig.do(request{role: "admin", cookie: rig.cookies["support"], method: "GET", path: "/organizations/org_a/credits"})
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestSessionViewListsMenusAndPermissionsOfTheRole(t *testing.T) {
	t.Parallel()
	tests := []struct {
		role      string
		wantMenus []string
		wantCan   string
		wantCant  string
	}{
		{"admin", []string{"dashboard", "tenants", "signup_review", "abuse_cases", "domains_disputes", "ip_pools", "plans_pricing", "platform_defaults", "staff_access", "audit"}, "admin:credits.write", ""},
		{"sre", []string{"dashboard", "ip_pools", "platform_defaults", "audit"}, "admin:read", "admin:credits.write"},
		{"abuse", []string{"tenants", "signup_review", "abuse_cases", "domains_disputes"}, "admin:org.suspend", "admin:org.lifecycle"},
		{"support", []string{"tenants", "staff_access"}, "admin:read", "admin:org.suspend"},
	}
	for _, tt := range tests {
		t.Run(tt.role, func(t *testing.T) {
			t.Parallel()
			rig := newEnv(t)
			rig.signIn(tt.role)
			rec := rig.do(request{role: tt.role, method: "GET", path: "/session"})
			require.Equal(t, http.StatusOK, rec.Code)
			var view struct {
				Role        string   `json:"role"`
				Permissions []string `json:"permissions"`
				Menus       []struct {
					ID string `json:"id"`
				} `json:"menus"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &view))
			ids := make([]string, 0, len(view.Menus))
			for _, m := range view.Menus {
				ids = append(ids, m.ID)
			}
			assert.ElementsMatch(t, tt.wantMenus, ids)
			assert.Equal(t, tt.role, view.Role)
			assert.Contains(t, view.Permissions, tt.wantCan)
			if tt.wantCant != "" {
				assert.NotContains(t, view.Permissions, tt.wantCant)
			}
		})
	}
}

func TestSessionCookieIsHardened(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	rig.signIn("admin")
	cookie := rig.cookies["admin"]
	assert.True(t, cookie.HttpOnly)
	assert.True(t, cookie.Secure, "an https console origin makes the cookie Secure")
	assert.Equal(t, http.SameSiteStrictMode, cookie.SameSite)

	rec := rig.do(request{role: "admin", method: "DELETE", path: "/session"})
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Negative(t, rec.Result().Cookies()[0].MaxAge, "logout clears the cookie")
}

// operations is every route with a valid request and the roles that may use it.
var operations = []struct {
	name    string
	method  string
	path    string
	body    string
	allowed []string
	rpc     string
}{
	{"settings.get", "GET", "/organizations/org_a/settings?key=sending.daily_quota", "", []string{"support", "abuse", "sre", "admin"}, "GetOrganizationSettings"},
	{"credits.ledger", "GET", "/organizations/org_a/credits?page_size=10", "", []string{"support", "abuse", "sre", "admin"}, "ListOrganizationCreditLedger"},
	{"audit.list", "GET", "/audit?action=org.&from=2026-12-01T00:00:00Z", "", []string{"sre", "admin"}, "ListAuditEvents"},
	{"settings.override", "PUT", "/organizations/org_a/settings/sending.daily_quota/override", `{"value":500,"reason":"Raised for launch","ticket":"SUP-1"}`, []string{"admin"}, "SetSettingOverride"},
	{"settings.clear_override", "POST", "/organizations/org_a/settings/sending.daily_quota/override/clear", `{"reason":"Launch over","ticket":"SUP-1"}`, []string{"admin"}, "ClearSettingOverride"},
	{"platform_settings.set", "PUT", "/platform/settings/sending.daily_quota", `{"value":100,"reason":"New default","ticket":"OPS-2"}`, []string{"admin"}, "SetPlatformSetting"},
	{"org.suspend", "POST", "/organizations/org_a/suspend", `{"code":"abuse","reason":"Spam run","ticket":"ABU-3"}`, []string{"abuse", "admin"}, "SuspendOrganization"},
	{"org.resume", "POST", "/organizations/org_a/resume", `{"reason":"Cleared","ticket":"ABU-3"}`, []string{"admin"}, "ResumeOrganization"},
	{"org.restore", "POST", "/organizations/org_a/restore", `{"reason":"Customer asked","ticket":"SUP-4"}`, []string{"admin"}, "RestoreOrganization"},
	{"org.set_plan", "POST", "/organizations/org_a/plan", `{"plan":"starter","reason":"Upgrade","ticket":"BIL-5"}`, []string{"admin"}, "SetOrganizationPlan"},
	{"credits.grant", "POST", "/organizations/org_a/credits/grants", `{"amount":500,"reason":"Goodwill","ticket":"SUP-6","idempotency_key":"grant-0001"}`, []string{"admin"}, "GrantCredit"},
	{"credits.reverse", "POST", "/organizations/org_a/credits/cre_1/reverse", `{"reason":"Granted twice","ticket":"SUP-6","idempotency_key":"rev-00001"}`, []string{"admin"}, "ReverseCreditEntry"},
	{"domain_disputes.list", "GET", "/domain-disputes?status=open", "", []string{"abuse", "admin"}, "ListDomainDisputes"},
	{"domain_disputes.get", "GET", "/domain-disputes/dsp_1", "", []string{"abuse", "admin"}, "GetDomainDispute"},
	{"domain_disputes.resolve", "POST", "/domain-disputes/dsp_1/resolve", `{"decision":"reject","reason":"No proof","ticket":"ABU-7"}`, []string{"abuse", "admin"}, "ResolveDomainDispute"},
	{"billing.sync_payment_methods", "POST", "/billing/payment-methods/sync", `{"dry_run":false,"reason":"Catalog change","ticket":"BIL-8"}`, []string{"admin"}, "SyncBillingPaymentMethods"},
}

func TestEveryOperationIsAuthorizedPerRole(t *testing.T) {
	t.Parallel()
	for _, operation := range operations {
		for _, role := range []string{"support", "abuse", "sre", "admin"} {
			t.Run(operation.name+"/"+role, func(t *testing.T) {
				t.Parallel()
				rig := newEnv(t)
				rig.signIn(role)
				rec := rig.do(request{role: role, method: operation.method, path: operation.path, body: operation.body})
				if contains(operation.allowed, role) {
					assert.Less(t, rec.Code, 300, rec.Body.String())
					require.NotEmpty(t, rig.core.Calls())
					last := rig.core.Last()
					assert.Equal(t, operation.rpc, last.RPC)
					assert.Equal(t, "Bearer "+adminToken, last.Bearer, "the staff console's service identity is presented")
					assert.NotEmpty(t, last.RequestID)
					return
				}
				assert.Equal(t, http.StatusForbidden, rec.Code)
				assert.Equal(t, "UNAUTHORIZED_SCOPE", reasonOf(t, rec))
				assert.Empty(t, rig.core.Calls(), "a role without the permission never reaches the core")
			})
		}
	}
}

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func TestEveryRouteIsCoveredByTheAuthorizationTable(t *testing.T) {
	t.Parallel()
	covered := map[string]bool{"session.create": true, "session.get": true, "session.delete": true}
	for _, operation := range operations {
		covered[operation.name] = true
	}
	for _, route := range newEnv(t).handler.Routes() {
		assert.True(t, covered[route.Name], "%s has no row in the authorization table", route.Name)
		if !strings.HasPrefix(route.Name, "session.") {
			assert.NotEmpty(t, route.Permission, "%s must name its permission", route.Name)
			assert.NotEmpty(t, route.Backing, "%s must name its AdminService RPC", route.Name)
		}
	}
}

func TestWritesNeedReasonAndTicket(t *testing.T) {
	t.Parallel()
	for _, operation := range operations {
		if operation.method == "GET" || operation.name == "billing.sync_payment_methods" {
			continue
		}
		for _, missing := range []string{"reason", "ticket"} {
			t.Run(operation.name+"/missing "+missing, func(t *testing.T) {
				t.Parallel()
				var body map[string]any
				require.NoError(t, json.Unmarshal([]byte(operation.body), &body))
				delete(body, missing)
				raw, err := json.Marshal(body)
				require.NoError(t, err)
				rig := newEnv(t)
				rig.signIn("admin")
				rec := rig.do(request{role: "admin", method: operation.method, path: operation.path, body: string(raw)})
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Equal(t, missing, decode(t, rec)["field"])
				assert.Empty(t, rig.core.Calls())
			})
		}
	}
}

func TestInvalidInputIsRefusedBeforeTheCore(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, method, path, body, wantField string
	}{
		{"organization id", "POST", "/organizations/not-an-org/resume", `{"reason":"ok","ticket":"T-1"}`, "organization_id"},
		{"reason with an email address", "POST", "/organizations/org_a/resume", `{"reason":"ask a@b.test","ticket":"T-1"}`, "reason"},
		{"ticket with spaces", "POST", "/organizations/org_a/resume", `{"reason":"ok","ticket":"T 1"}`, "ticket"},
		{"unknown suspension code", "POST", "/organizations/org_a/suspend", `{"code":"fun","reason":"ok","ticket":"T-1"}`, "code"},
		{"zero credit", "POST", "/organizations/org_a/credits/grants", `{"amount":0,"reason":"ok","ticket":"T-1","idempotency_key":"grant-0001"}`, "amount"},
		{"credit without idempotency key", "POST", "/organizations/org_a/credits/grants", `{"amount":5,"reason":"ok","ticket":"T-1"}`, "idempotency_key"},
		{"expiry in the past", "POST", "/organizations/org_a/credits/grants", `{"amount":5,"reason":"ok","ticket":"T-1","idempotency_key":"grant-0001","expires_at":"2001-01-01T00:00:00Z"}`, "expires_at"},
		{"expiry not a time", "PUT", "/organizations/org_a/settings/sending.daily_quota/override", `{"value":1,"reason":"ok","ticket":"T-1","expires_at":"soon"}`, "expires_at"},
		{"setting key", "PUT", "/organizations/org_a/settings/Bad_Key/override", `{"value":1,"reason":"ok","ticket":"T-1"}`, "key"},
		{"setting value object", "PUT", "/organizations/org_a/settings/sending.daily_quota/override", `{"value":{"a":1},"reason":"ok","ticket":"T-1"}`, "value"},
		{"dispute decision", "POST", "/domain-disputes/dsp_1/resolve", `{"decision":"maybe","reason":"ok","ticket":"T-1"}`, "decision"},
		{"dispute id", "GET", "/domain-disputes/zzz", "", "dispute_id"},
		{"dispute status filter", "GET", "/domain-disputes?status=nope", "", "status"},
		{"plan name", "POST", "/organizations/org_a/plan", `{"plan":"Not A Plan","reason":"ok","ticket":"T-1"}`, "plan"},
		{"unknown body field", "POST", "/organizations/org_a/resume", `{"reason":"ok","ticket":"T-1","extra":1}`, ""},
		{"not json", "POST", "/organizations/org_a/resume", `reason=ok`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rig := newEnv(t)
			rig.signIn("admin")
			rec := rig.do(request{role: "admin", method: tt.method, path: tt.path, body: tt.body})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantField, strings.TrimSpace(asString(decode(t, rec)["field"])))
			assert.Empty(t, rig.core.Calls())
		})
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func TestRequestBodyMustBeJSONAndSmall(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	rig.signIn("admin")
	req := httptest.NewRequestWithContext(t.Context(), "POST", staffapi.Prefix+"/organizations/org_a/resume", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set(staff.DefaultSubjectHeader, "admin@corp.test")
	req.Header.Set(staff.DefaultIngressHeader, ingressToken)
	req.Header.Set("Origin", consoleOrigin)
	req.Header.Set(staffapi.CSRFHeader, rig.csrf["admin"])
	req.AddCookie(rig.cookies["admin"])
	rec := httptest.NewRecorder()
	rig.handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)

	huge := `{"reason":"` + strings.Repeat("a", 70<<10) + `","ticket":"T-1"}`
	rec = rig.do(request{role: "admin", method: "POST", path: "/organizations/org_a/resume", body: huge})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, rig.core.Calls())
}

func TestWriteSendsTheStaffMemberToTheCore(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	rig.signIn("admin")
	rec := rig.do(request{
		role: "admin", method: "POST", path: "/organizations/org_a/credits/grants",
		body: `{"amount":500,"reason":"Goodwill","ticket":"SUP-6","idempotency_key":"grant-0001"}`,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"created":true`)
	sent, ok := rig.core.Last().Message.(*corev1.GrantCreditRequest)
	require.True(t, ok)
	assert.Equal(t, "stf-admin", sent.GetStaffId(), "the roster ID, never the SSO subject, goes to the core")
	assert.Equal(t, "SUP-6", sent.GetTicket())
	assert.EqualValues(t, 500, sent.GetAmount())
}

func TestCoreErrorsKeepTheirReasonWithoutLeakingInternals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantReason string
	}{
		{"unreachable core", connect.NewError(connect.CodeUnavailable, assert.AnError), http.StatusServiceUnavailable, "UNAVAILABLE"},
		{"unclassified failure", assert.AnError, http.StatusInternalServerError, "INTERNAL"},
		{"credit reason", reason.NewError(reason.CreditEntryNotReversible, "the entry is a reversal", nil), http.StatusConflict, "CREDIT_ENTRY_NOT_REVERSIBLE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rig := newEnv(t)
			rig.signIn("admin")
			rig.core.Err = tt.err
			rec := rig.do(request{role: "admin", method: "GET", path: "/organizations/org_a/credits"})
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantReason, reasonOf(t, rec))
			assert.NotContains(t, rec.Body.String(), assert.AnError.Error())
		})
	}
}

func TestUnknownRouteIs404(t *testing.T) {
	t.Parallel()
	rig := newEnv(t)
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/admin/v1/nothing", http.NoBody)
	rec := httptest.NewRecorder()
	rig.handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
}

func TestNewRejectsBadOptions(t *testing.T) {
	t.Parallel()
	_, err := staffapi.New(staffapi.Options{Origin: consoleOrigin})
	require.ErrorIs(t, err, staffapi.ErrOptions)
}
