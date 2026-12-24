package rpc_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/httpapi"
)

// The cross-tenant isolation suite, REST layer. The REST adapter runs over
// the same real Mail Core as the RPC suite (it lives in this package because
// depguard keeps internal/core out of internal/httpapi tests). Its surface is
// read from the OpenAPI document: a new route fails
// TestEveryRESTRouteHasAnIsolationCaseOrExemption until it has a case in
// restCases or falls under a restExemptions prefix with a reason.

// restOperation is one method and path template of the OpenAPI document.
type restOperation struct {
	method   string
	template string
}

func (op restOperation) String() string { return op.method + " " + op.template }

// openAPIOperations lists every operation of the embedded OpenAPI document.
func openAPIOperations(t *testing.T) []restOperation {
	t.Helper()
	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(httpapi.OpenAPI(), &document))
	var operations []restOperation
	for template, methods := range document.Paths {
		for method := range methods {
			switch method {
			case "get", "post", "put", "patch", "delete":
				operations = append(operations, restOperation{method: strings.ToUpper(method), template: template})
			}
		}
	}
	require.NotEmpty(t, operations)
	return operations
}

// restExemption exempts every route under a path prefix.
type restExemption struct {
	prefix string
	reason string
	// test is the test ("dir:TestName") that proves the isolation of the
	// routes, when one exists.
	test string
}

var restExemptions = []restExemption{
	{prefix: "/v1/openapi.json", reason: "the public API document: no tenant data, no credential"},
	{
		prefix: "/v1/tools", test: "internal/core/rpc:TestCrossTenantToolDenial",
		reason: "the tool registry forwards the caller's own bearer key to the RPCs above (internal/tools/core.go coreRequest); isolation_tools_test.go attacks every registered tool through this endpoint and MCP",
	},
	{
		prefix: "/console/v1/", test: "internal/core/rpc:TestCrossTenantConsoleOrgAccess",
		reason: "console BFF: a cookie session and CSRF token map to console RPCs, whose org access is a membership check",
	},
	{
		prefix: "/jmap/", test: "internal/httpapi:TestWebmailRefusesAnotherAccountAndTenant",
		reason: "webmail proxy: the mailbox app password fixes the one account it may open",
	},
	{
		prefix: "/.well-known/jmap", test: "internal/httpapi:TestWebmailRefusesAnotherAccountAndTenant",
		reason: "the JMAP discovery redirect: no tenant data",
	},
}

func isRESTExempt(template string) bool {
	for _, exemption := range restExemptions {
		if strings.HasPrefix(template, exemption.prefix) {
			return true
		}
	}
	return false
}

// restCase is one REST route attacked with another tenant's resource IDs.
type restCase struct {
	op      restOperation
	args    func(victim isolationOrg) map[string]string // path parameters
	query   string                                      // raw query string
	body    string                                      // JSON body; empty for none
	outcome isolationOutcome
	// statuses are the HTTP statuses a denied route may answer with; empty
	// means 404 or 403.
	statuses []int
}

func restRoute(method, template string, args func(isolationOrg) map[string]string, outcome isolationOutcome) restCase {
	return restCase{op: restOperation{method, template}, args: args, outcome: outcome}
}

func (c restCase) withBody(body string) restCase { c.body = body; return c }

func (c restCase) withQuery(query string) restCase { c.query = query; return c }

func (c restCase) answering(statuses ...int) restCase { c.statuses = statuses; return c }

// path fills the template's parameters with the victim's IDs.
func (c restCase) path(victim isolationOrg) string {
	path := c.op.template
	for name, value := range c.args(victim) {
		path = strings.ReplaceAll(path, "{"+name+"}", value)
	}
	return path
}

func noArgs(isolationOrg) map[string]string { return nil }

func domainArgs(v isolationOrg) map[string]string { return map[string]string{"id": v.domainID} }

func scheduleArgs(v isolationOrg) map[string]string {
	return map[string]string{"id": v.scheduleID}
}

func campaignArgs(v isolationOrg) map[string]string {
	return map[string]string{"id": v.campaignID}
}

func settingArgs(isolationOrg) map[string]string {
	return map[string]string{"key": "sending.daily_quota"}
}

func mailboxArgs(v isolationOrg) map[string]string {
	return map[string]string{"id": v.domainID, "mailbox_id": v.mailboxID}
}

func idArgs(id func(isolationOrg) string) func(isolationOrg) map[string]string {
	return func(v isolationOrg) map[string]string { return map[string]string{"id": id(v)} }
}

// restCases is the table: one row per tenant route of the OpenAPI document.
func restCases() []restCase {
	const denied, scoped = outcomeDenied, outcomeScoped
	return []restCase{
		// Audit log and data exports.
		restRoute("GET", "/v1/audit", noArgs, scoped),
		restRoute("POST", "/v1/privacy/exports", noArgs, scoped).answering(http.StatusAccepted).withBody(`{"subject":"organization"}`),
		restRoute("GET", "/v1/privacy/exports", noArgs, scoped),
		restRoute("GET", "/v1/privacy/exports/{id}", idArgs(func(v isolationOrg) string { return v.exportID }), denied),
		restRoute("GET", "/v1/privacy/exports/{id}/download", idArgs(func(v isolationOrg) string { return v.exportID }), denied),

		// Messages.
		restRoute("POST", "/v1/send/transactional", noArgs, denied).answering(http.StatusConflict, http.StatusUnprocessableEntity, http.StatusForbidden, http.StatusNotFound).
			withBody(`{"from":"ceo@{victim_domain}","to":["ana@example.org"],"subject":"x","text":"x"}`),
		restRoute("POST", "/v1/messages/lint", noArgs, scoped).
			withBody(`{"from":"ceo@{victim_domain}","to":["ana@example.org"],"subject":"x","text":"x"}`),
		restRoute("GET", "/v1/messages/{id}", idArgs(func(v isolationOrg) string { return v.messageID }), denied),
		restRoute("GET", "/v1/messages/{id}/events", idArgs(func(v isolationOrg) string { return v.messageID }), denied),

		// Domains and DNS.
		restRoute("POST", "/v1/domains", noArgs, denied).answering(http.StatusConflict).withBody(`{"name":"{victim_domain}"}`),
		restRoute("GET", "/v1/domains", noArgs, scoped),
		restRoute("POST", "/v1/domain-disputes", noArgs, scoped).withBody(`{"name":"{victim_domain}","contact":"dns admin of {caller}"}`),
		restRoute("GET", "/v1/domains/{id}", domainArgs, denied),
		restRoute("PATCH", "/v1/domains/{id}", domainArgs, denied).withBody(`{"paused":true}`),
		restRoute("DELETE", "/v1/domains/{id}", domainArgs, denied),
		restRoute("GET", "/v1/domains/{id}/dns-plan", domainArgs, denied),
		restRoute("GET", "/v1/domains/{id}/dmarc", domainArgs, denied),
		restRoute("GET", "/v1/domains/{id}/tls-reports", domainArgs, denied),
		restRoute("POST", "/v1/domains/{id}/verify", domainArgs, denied),
		restRoute("POST", "/v1/domains/{id}/dkim/rotate", domainArgs, denied),
		restRoute("POST", "/v1/domains/{id}/dns-connection", domainArgs, denied).withBody(`{"provider":"memory","credentials":{"api_token":"` + dnsCanary + `"}}`),
		restRoute("GET", "/v1/domains/{id}/dns-connection", domainArgs, denied),
		restRoute("DELETE", "/v1/domains/{id}/dns-connection", domainArgs, denied),
		restRoute("POST", "/v1/domains/{id}/dns-connection/apply", domainArgs, denied).withBody(`{}`),
		restRoute("GET", "/v1/dns-providers", noArgs, scoped),
		restRoute("GET", "/v1/dns-connections", noArgs, scoped),

		// Inbound mail.
		restRoute("GET", "/v1/domains/{id}/inbound", domainArgs, denied),
		restRoute("PATCH", "/v1/domains/{id}/inbound", domainArgs, denied).withBody(`{"enabled":false}`),
		restRoute("POST", "/v1/domains/{id}/mailboxes", domainArgs, denied).withBody(`{"local_part":"mallory"}`),
		restRoute("GET", "/v1/domains/{id}/mailboxes", domainArgs, denied),
		restRoute("GET", "/v1/domains/{id}/mailboxes/{mailbox_id}", mailboxArgs, denied),
		restRoute("PATCH", "/v1/domains/{id}/mailboxes/{mailbox_id}", mailboxArgs, denied).withBody(`{"active":false}`),
		restRoute("DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}", mailboxArgs, denied),
		restRoute("POST", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords", mailboxArgs, denied).withBody(`{"label":"evil"}`),
		restRoute("GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords", mailboxArgs, denied),
		restRoute("DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords/{app_password_id}", func(v isolationOrg) map[string]string {
			return map[string]string{"id": v.domainID, "mailbox_id": v.mailboxID, "app_password_id": v.appPassword}
		}, denied),
		restRoute("GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares", mailboxArgs, denied),
		restRoute("PUT", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}", shareArgs, denied).withBody(`{"rights":"read_write"}`),
		restRoute("DELETE", "/v1/domains/{id}/mailboxes/{mailbox_id}/shares/{grantee_mailbox_id}", shareArgs, denied),
		restRoute("POST", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests", mailboxArgs, denied).withBody(`{"kind":"erase"}`),
		restRoute("GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests", mailboxArgs, denied),
		restRoute("GET", "/v1/domains/{id}/mailboxes/{mailbox_id}/data-requests/{request_id}", func(v isolationOrg) map[string]string {
			return map[string]string{"id": v.domainID, "mailbox_id": v.mailboxID, "request_id": v.dataRequest}
		}, denied),
		restRoute("POST", "/v1/domains/{id}/aliases", domainArgs, denied).withBody(`{"local_part":"evil","targets":["ana@{victim_domain}"]}`),
		restRoute("GET", "/v1/domains/{id}/aliases", domainArgs, denied),
		restRoute("DELETE", "/v1/domains/{id}/aliases/{alias_id}", func(v isolationOrg) map[string]string {
			return map[string]string{"id": v.domainID, "alias_id": v.aliasID}
		}, denied),
		restRoute("POST", "/v1/domains/{id}/inbound-routes", domainArgs, denied).withBody(`{"match_pattern":"evil+*","webhook_url":"https://hooks.acme.example/evil"}`),
		restRoute("GET", "/v1/domains/{id}/inbound-routes", domainArgs, denied),
		restRoute("GET", "/v1/domains/{id}/inbound-routes/{route_id}", routeArgs, denied),
		restRoute("DELETE", "/v1/domains/{id}/inbound-routes/{route_id}", routeArgs, denied),
		restRoute("GET", "/v1/mail/search", noArgs, scoped).withQuery("q={victim_domain}"),

		// Suppressions, credentials, webhooks, usage and reputation.
		restRoute("GET", "/v1/suppressions", noArgs, scoped),
		restRoute("POST", "/v1/suppressions", noArgs, scoped).withBody(`{"email":"new-{caller}@example.org"}`),
		restRoute("GET", "/v1/suppressions/check", noArgs, scoped).withQuery("email={victim_email}"),
		restRoute("DELETE", "/v1/suppressions/{email}", func(v isolationOrg) map[string]string { return map[string]string{"email": v.email} }, denied),
		restRoute("POST", "/v1/credentials", noArgs, denied).withBody(`{"name":"x","kind":"live","scopes":["send:tx"],"domain_id":"{victim_domain_id}"}`),
		restRoute("GET", "/v1/credentials", noArgs, scoped),
		restRoute("DELETE", "/v1/credentials/{id}", idArgs(func(v isolationOrg) string { return v.credentialID }), denied),
		restRoute("POST", "/v1/webhooks", noArgs, scoped).withBody(`{"url":"https://hooks.acme.example/new-{caller}","events":["email.delivered"]}`),
		restRoute("GET", "/v1/webhooks", noArgs, scoped),
		restRoute("DELETE", "/v1/webhooks/{id}", idArgs(func(v isolationOrg) string { return v.endpointID }), denied),
		restRoute("GET", "/v1/webhooks/{id}/deliveries", idArgs(func(v isolationOrg) string { return v.endpointID }), denied),
		restRoute("POST", "/v1/webhooks/deliveries/{id}/replay", idArgs(func(v isolationOrg) string { return v.deliveryID }), denied),
		// Schedules.
		restRoute("POST", "/v1/schedules", noArgs, denied).withBody(`{"domain_id":"{victim_domain_id}","kind":"cron","cron_expr":"0 9 * * *","timezone":"UTC","payload":{"from":"ceo@{victim_domain}","recipients":[{"email":"ana@example.org"}],"subject":"x","text":"x"}}`),
		restRoute("GET", "/v1/schedules", noArgs, scoped),
		restRoute("GET", "/v1/schedules/{id}", scheduleArgs, denied),
		restRoute("POST", "/v1/schedules/{id}/pause", scheduleArgs, denied),
		restRoute("POST", "/v1/schedules/{id}/resume", scheduleArgs, denied),
		restRoute("DELETE", "/v1/schedules/{id}", scheduleArgs, denied),

		// Campaigns.
		restRoute("POST", "/v1/campaigns", noArgs, denied).withBody(`{"name":"x","domain_id":"{victim_domain_id}","audience_id":"{victim_audience_id}","template_slug":"{victim_template_slug}","from":"news@{victim_domain}"}`),
		restRoute("GET", "/v1/campaigns", noArgs, scoped),
		restRoute("GET", "/v1/campaigns/{id}", campaignArgs, denied),
		restRoute("PATCH", "/v1/campaigns/{id}", campaignArgs, denied).withBody(`{"name":"hijacked"}`),
		restRoute("POST", "/v1/campaigns/{id}/schedule", campaignArgs, denied).withBody(`{}`),
		restRoute("POST", "/v1/campaigns/{id}/pause", campaignArgs, denied),
		restRoute("POST", "/v1/campaigns/{id}/resume", campaignArgs, denied),
		restRoute("POST", "/v1/campaigns/{id}/cancel", campaignArgs, denied),

		// Settings: a key names a catalog entry, never another organization's data.
		restRoute("GET", "/v1/settings", noArgs, scoped),
		restRoute("GET", "/v1/settings/{key}", settingArgs, scoped),
		restRoute("PATCH", "/v1/settings/{key}", settingArgs, scoped).withBody(`{"value": 700}`),
		restRoute("GET", "/v1/usage", noArgs, scoped),
		restRoute("POST", "/v1/billing/checkout", noArgs, scoped).withBody(`{"plan":"starter"}`),
		restRoute("POST", "/v1/billing/portal", noArgs, scoped),
		restRoute("POST", "/v1/billing/credits/checkout", noArgs, scoped).withBody(`{"amount":5000}`),
		restRoute("GET", "/v1/credits", noArgs, scoped),
		restRoute("GET", "/v1/credits/ledger", noArgs, scoped),
		restRoute("GET", "/v1/reputation", noArgs, scoped),

		// Contacts and audiences.
		restRoute("POST", "/v1/contacts", noArgs, scoped).
			withBody(`{"email":"new-{caller}@leads.example","provenance":"known","consent":{"source":"signup_form","at":"2026-11-01T10:00:00Z"}}`),
		restRoute("GET", "/v1/contacts", noArgs, scoped),
		restRoute("GET", "/v1/contacts/{id}", idArgs(func(v isolationOrg) string { return v.contactID }), denied),
		restRoute("DELETE", "/v1/contacts/{id}", idArgs(func(v isolationOrg) string { return v.contactID }), denied),
		restRoute("POST", "/v1/contacts/{id}/confirmation-token", idArgs(func(v isolationOrg) string { return v.contactID }), denied).
			answering(http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable),
		restRoute("POST", "/v1/contacts/{id}/confirmation", idArgs(func(v isolationOrg) string { return v.contactID }), denied).
			withBody(`{"from":"news@{caller}.example"}`).
			answering(http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable),
		restRoute("POST", "/v1/contacts/{id}/export", idArgs(func(v isolationOrg) string { return v.contactID }), denied),
		restRoute("POST", "/v1/contacts/{id}/erase", idArgs(func(v isolationOrg) string { return v.contactID }), denied),
		restRoute("POST", "/v1/contacts:import", noArgs, scoped).
			withBody("email,consent_source,consent_at\nnew-{caller}@leads.example,import,2026-11-01\n").withQuery("provenance=known"),
		restRoute("GET", "/v1/contacts/imports/{id}", idArgs(func(v isolationOrg) string { return v.importID }), denied),
		restRoute("POST", "/v1/audiences", noArgs, scoped).withBody(`{"name":"new-{caller}","kind":"static"}`),
		restRoute("GET", "/v1/audiences", noArgs, scoped),
		restRoute("POST", "/v1/audiences/preview", noArgs, scoped).withBody(`{"filter":{"field":"status","op":"eq","value":"subscribed"}}`),
		restRoute("GET", "/v1/audiences/{id}", idArgs(func(v isolationOrg) string { return v.audienceID }), denied),
		restRoute("PATCH", "/v1/audiences/{id}", idArgs(func(v isolationOrg) string { return v.audienceID }), denied).withBody(`{"name":"taken-over","kind":"static"}`),
		restRoute("DELETE", "/v1/audiences/{id}", idArgs(func(v isolationOrg) string { return v.audienceID }), denied),
		restRoute("POST", "/v1/audiences/{id}/members", idArgs(func(v isolationOrg) string { return v.audienceID }), denied).withBody(`{"contact_ids":["{victim_contact_id}"]}`),
		restRoute("POST", "/v1/audiences/{id}/members/remove", idArgs(func(v isolationOrg) string { return v.audienceID }), denied).withBody(`{"contact_ids":["{victim_contact_id}"]}`),
		// Templates.
		restRoute("POST", "/v1/templates", noArgs, scoped).withBody(`{"slug":"new-{caller}","name":"New","subject":"Hi","html":"<p>Hi</p>"}`),
		restRoute("GET", "/v1/templates", noArgs, scoped),
		restRoute("POST", "/v1/templates/validate", noArgs, scoped).withBody(`{"subject":"Hi","html":"<p>Hi</p>"}`),
		restRoute("GET", "/v1/templates/{id}", templateArgs, denied),
		restRoute("DELETE", "/v1/templates/{id}", templateArgs, denied),
		restRoute("GET", "/v1/templates/{id}/versions", templateArgs, denied),
		restRoute("POST", "/v1/templates/{id}/preview", templateArgs, denied).withBody(`{}`),
		restRoute("POST", "/v1/templates/{id}/versions/{version}/publish", func(v isolationOrg) map[string]string {
			return map[string]string{"id": v.templateID, "version": "1"}
		}, denied),
	}
}

func templateArgs(v isolationOrg) map[string]string { return map[string]string{"id": v.templateID} }

func shareArgs(v isolationOrg) map[string]string {
	return map[string]string{"id": v.domainID, "mailbox_id": v.mailboxID, "grantee_mailbox_id": v.granteeID}
}

func routeArgs(v isolationOrg) map[string]string {
	return map[string]string{"id": v.domainID, "route_id": v.routeID}
}

func TestEveryRESTRouteHasAnIsolationCaseOrExemption(t *testing.T) {
	t.Parallel()
	cased := map[string]bool{}
	for _, c := range restCases() {
		assert.False(t, cased[c.op.String()], "%s has two cases", c.op)
		cased[c.op.String()] = true
	}
	listed := map[string]bool{}
	var unexplained []string
	for _, op := range openAPIOperations(t) {
		listed[op.String()] = true
		if exempt := isRESTExempt(op.template); !exempt && !cased[op.String()] {
			unexplained = append(unexplained, op.String())
		}
		if exempt := isRESTExempt(op.template); exempt && cased[op.String()] {
			assert.Fail(t, "overlap", "%s has a case and falls under an exemption", op)
		}
	}
	assert.Empty(t, unexplained, "these routes have no cross-tenant case: add one to restCases, or exempt a prefix in restExemptions with a reason")
	for name := range cased {
		assert.True(t, listed[name], "%s is in restCases but not in the OpenAPI document (stale case)", name)
	}
	for _, exemption := range restExemptions {
		assert.NotEmpty(t, strings.TrimSpace(exemption.reason), "%s: an exemption needs a reason", exemption.prefix)
		if exemption.test != "" {
			requireTestExists(t, exemption.test)
		}
	}
}

func TestCrossTenantRESTDenial(t *testing.T) {
	t.Parallel()
	stack := newIsolationStack(t)
	api, err := httpapi.New(httpapi.Options{CoreURL: stack.coreURL, RateLimit: httpapi.RateLimit{Rate: 1000, Burst: 1000}})
	require.NoError(t, err)
	before := [2]string{stack.snapshot(stack.orgs[0]), stack.snapshot(stack.orgs[1])}

	t.Run("attacks", func(t *testing.T) {
		for _, c := range restCases() {
			for direction := range stack.orgs {
				caller, victim := stack.orgs[direction], stack.orgs[1-direction]
				t.Run(c.op.String()+" "+caller.label+" names "+victim.label, func(t *testing.T) {
					t.Parallel()
					status, body, request := c.attack(t.Context(), api, caller, victim)
					c.assertIsolated(t, status, body, request, victim)
				})
			}
		}
	})

	assert.Equal(t, before[0], stack.snapshot(stack.orgs[0]), "organization A is unchanged by B's requests")
	assert.Equal(t, before[1], stack.snapshot(stack.orgs[1]), "organization B is unchanged by A's requests")
}

// attack sends the route's request as caller, naming the victim's resources,
// and returns the status, the response body and the request text (path,
// query and body) the caller supplied.
func (c restCase) attack(ctx context.Context, api http.Handler, caller, victim isolationOrg) (status int, body, request string) {
	target := c.path(victim)
	if c.query != "" {
		target += "?" + c.fill(c.query, caller, victim)
	}
	payload := c.fill(c.body, caller, victim)
	req := httptest.NewRequestWithContext(ctx, c.op.method, target, strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+caller.key)
	req.Header.Set("Idempotency-Key", "attack-"+caller.label+"-"+c.op.method+"-"+c.op.template)
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	api.ServeHTTP(recorder, req)
	return recorder.Code, recorder.Body.String(), target + " " + payload
}

// fill replaces the placeholders of a body or query template.
func (c restCase) fill(text string, caller, victim isolationOrg) string {
	return strings.NewReplacer(
		"{victim_domain_id}", victim.domainID, "{victim_domain}", victim.domainName,
		"{victim_audience_id}", victim.audienceID, "{victim_template_slug}", victim.promoSlug,
		"{victim_email}", victim.email, "{victim_contact_id}", victim.contactID, "{caller}", strings.ToLower(caller.label),
	).Replace(text)
}

func (c restCase) assertIsolated(t *testing.T, status int, body, request string, victim isolationOrg) {
	t.Helper()
	switch c.outcome {
	case outcomeDenied:
		allowed := c.statuses
		if len(allowed) == 0 {
			allowed = []int{http.StatusNotFound, http.StatusForbidden}
		}
		assert.Contains(t, allowed, status, "a caller must not reach another tenant's resource: %s", body)
	case outcomeScoped:
		assert.Less(t, status, 300, "%s", body)
		assert.GreaterOrEqual(t, status, 200, "%s", body)
	case outcomeRefusedKey:
		assert.Equal(t, http.StatusUnauthorized, status)
	}
	for _, marker := range victim.markers {
		if strings.Contains(request, marker) {
			continue // the caller supplied it; echoing it back reveals nothing new
		}
		assert.NotContains(t, body, marker, "the response leaks organization %s's data", victim.label)
	}
}
