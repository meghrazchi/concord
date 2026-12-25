package staffapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/staff"
)

// Menu backing: how much of a menu the Mail Core's RPCs support.
const (
	backingFull    = "full"
	backingPartial = "partial"
	backingNone    = "none"
)

type menu struct {
	ID      string `json:"id"`
	Backing string `json:"backing"`
	// roles that see the menu (ADR-026, menus by staff role).
	roles []staff.Role
}

// menus lists the staff console's menus (ADR-026 addendum) with the roles
// that see them and how much of each the Mail Core can serve today.
var menus = []menu{
	{ID: "dashboard", Backing: backingNone, roles: []staff.Role{staff.RoleAdmin, staff.RoleSRE}},
	{ID: "tenants", Backing: backingPartial, roles: []staff.Role{staff.RoleAdmin, staff.RoleAbuse, staff.RoleSupport}},
	{ID: "signup_review", Backing: backingNone, roles: []staff.Role{staff.RoleAdmin, staff.RoleAbuse}},
	{ID: "abuse_cases", Backing: backingNone, roles: []staff.Role{staff.RoleAdmin, staff.RoleAbuse}},
	{ID: "domains_disputes", Backing: backingFull, roles: []staff.Role{staff.RoleAdmin, staff.RoleAbuse}},
	{ID: "ip_pools", Backing: backingNone, roles: []staff.Role{staff.RoleAdmin, staff.RoleSRE}},
	{ID: "plans_pricing", Backing: backingPartial, roles: []staff.Role{staff.RoleAdmin}},
	{ID: "platform_defaults", Backing: backingPartial, roles: []staff.Role{staff.RoleAdmin, staff.RoleSRE}},
	{ID: "staff_access", Backing: backingNone, roles: []staff.Role{staff.RoleAdmin, staff.RoleSupport}},
	{ID: "audit", Backing: backingFull, roles: []staff.Role{staff.RoleAdmin, staff.RoleSRE}},
}

// Rows of the Mail Core RPCs behind the routes.
const rpcPrefix = "concord.core.v1.AdminService/"

func (h *Handler) buildRoutes() []Route {
	var routes []Route
	for _, group := range [][]Route{
		h.sessionRoutes(), h.settingsRoutes(), h.organizationRoutes(), h.creditRoutes(), h.disputeRoutes(), h.billingRoutes(), h.auditRoutes(),
	} {
		routes = append(routes, group...)
	}
	return routes
}

func (h *Handler) sessionRoutes() []Route {
	return []Route{
		{Name: "session.create", Method: "POST", Path: "/session", anonymousSession: true, run: h.createSession},
		{Name: "session.get", Method: "GET", Path: "/session", run: h.getSession},
		{Name: "session.delete", Method: "DELETE", Path: "/session", Write: true, run: h.deleteSession},
	}
}

func (h *Handler) settingsRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		{
			Name: "settings.get", Method: "GET", Path: "/organizations/{org}/settings", Permission: staff.PermRead,
			Backing: rpcPrefix + "GetOrganizationSettings",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				settings, err := admin.OrganizationSettings(r.Context(), caller.actor, r.PathValue("org"), r.URL.Query().Get("key"))
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, &corev1.GetOrganizationSettingsResponse{Settings: settings})
				return resultOK
			},
		},
		{
			Name: "settings.override", Method: "PUT", Path: "/organizations/{org}/settings/{key}/override", Write: true,
			Permission: staff.PermSettingsWrite, Backing: rpcPrefix + "SetSettingOverride",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					Value     any    `json:"value"`
					Reason    string `json:"reason"`
					Ticket    string `json:"ticket"`
					ExpiresAt string `json:"expires_at"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				expiresAt, err := parseOptionalTime(body.ExpiresAt)
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				setting, err := admin.SetSettingOverride(r.Context(), caller.actor, staff.SettingOverride{
					OrgID: r.PathValue("org"), Key: r.PathValue("key"), Value: body.Value,
					Justification: staff.Justification{Reason: body.Reason, Ticket: body.Ticket}, ExpiresAt: expiresAt,
				})
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, &corev1.SetSettingOverrideResponse{Setting: setting})
				return resultOK
			},
		},
		{
			Name: "settings.clear_override", Method: "POST", Path: "/organizations/{org}/settings/{key}/override/clear", Write: true,
			Permission: staff.PermSettingsWrite, Backing: rpcPrefix + "ClearSettingOverride",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body justificationBody
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				setting, err := admin.ClearSettingOverride(r.Context(), caller.actor, r.PathValue("org"), r.PathValue("key"), body.justification())
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, &corev1.ClearSettingOverrideResponse{Setting: setting})
				return resultOK
			},
		},
		{
			Name: "platform_settings.set", Method: "PUT", Path: "/platform/settings/{key}", Write: true,
			Permission: staff.PermPlatformSettingsWrite, Backing: rpcPrefix + "SetPlatformSetting",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					justificationBody
					Value any `json:"value"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				res, err := admin.SetPlatformSetting(r.Context(), caller.actor, r.PathValue("key"), body.Value, body.justification())
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, res)
				return resultOK
			},
		},
	}
}

func (h *Handler) organizationRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		organizationRoute("org.suspend", "/organizations/{org}/suspend", staff.PermOrgSuspend, "SuspendOrganization",
			func(r *http.Request, caller *requestCall, body *organizationBody) (*corev1.Organization, error) {
				return admin.SuspendOrganization(r.Context(), caller.actor, r.PathValue("org"), body.Code, body.justification())
			}),
		organizationRoute("org.resume", "/organizations/{org}/resume", staff.PermOrgLifecycle, "ResumeOrganization",
			func(r *http.Request, caller *requestCall, body *organizationBody) (*corev1.Organization, error) {
				return admin.ResumeOrganization(r.Context(), caller.actor, r.PathValue("org"), body.justification())
			}),
		organizationRoute("org.restore", "/organizations/{org}/restore", staff.PermOrgLifecycle, "RestoreOrganization",
			func(r *http.Request, caller *requestCall, body *organizationBody) (*corev1.Organization, error) {
				return admin.RestoreOrganization(r.Context(), caller.actor, r.PathValue("org"), body.justification())
			}),
		organizationRoute("org.set_plan", "/organizations/{org}/plan", staff.PermOrgPlan, "SetOrganizationPlan",
			func(r *http.Request, caller *requestCall, body *organizationBody) (*corev1.Organization, error) {
				return admin.SetOrganizationPlan(r.Context(), caller.actor, r.PathValue("org"), body.Plan, body.justification())
			}),
	}
}

func (h *Handler) creditRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		{
			Name: "credits.ledger", Method: "GET", Path: "/organizations/{org}/credits", Permission: staff.PermRead,
			Backing: rpcPrefix + "ListOrganizationCreditLedger",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				query := r.URL.Query()
				res, err := admin.CreditLedger(r.Context(), caller.actor, r.PathValue("org"), intParam(query.Get("page_size")), query.Get("page_token"))
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, res)
				return resultOK
			},
		},
		{
			Name: "credits.grant", Method: "POST", Path: "/organizations/{org}/credits/grants", Write: true,
			Permission: staff.PermCreditsWrite, Backing: rpcPrefix + "GrantCredit",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					justificationBody
					Amount         int64  `json:"amount"`
					ExpiresAt      string `json:"expires_at"`
					IdempotencyKey string `json:"idempotency_key"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				expiresAt, err := parseOptionalTime(body.ExpiresAt)
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				entry, created, err := admin.GrantCredit(r.Context(), caller.actor, staff.CreditGrant{
					OrgID: r.PathValue("org"), Amount: body.Amount, Justification: body.justification(),
					ExpiresAt: expiresAt, IdempotencyKey: body.IdempotencyKey,
				})
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, createdStatus(created), &corev1.GrantCreditResponse{Entry: entry, Created: created})
				return resultOK
			},
		},
		{
			Name: "credits.reverse", Method: "POST", Path: "/organizations/{org}/credits/{entry}/reverse", Write: true,
			Permission: staff.PermCreditsWrite, Backing: rpcPrefix + "ReverseCreditEntry",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					justificationBody
					IdempotencyKey string `json:"idempotency_key"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				entry, created, err := admin.ReverseCredit(r.Context(), caller.actor, r.PathValue("org"), r.PathValue("entry"), body.IdempotencyKey, body.justification())
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, createdStatus(created), &corev1.ReverseCreditEntryResponse{Entry: entry, Created: created})
				return resultOK
			},
		},
	}
}

func (h *Handler) disputeRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		{
			Name: "domain_disputes.list", Method: "GET", Path: "/domain-disputes", Permission: staff.PermDisputesRead,
			Backing: rpcPrefix + "ListDomainDisputes",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				query := r.URL.Query()
				page, err := admin.ListDomainDisputes(r.Context(), caller.actor, query.Get("status"), intParam(query.Get("page_size")), query.Get("page_token"))
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, &corev1.ListDomainDisputesResponse{Disputes: page.Disputes, NextPageToken: page.NextPageToken})
				return resultOK
			},
		},
		{
			Name: "domain_disputes.get", Method: "GET", Path: "/domain-disputes/{dispute}", Permission: staff.PermDisputesRead,
			Backing: rpcPrefix + "GetDomainDispute",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				res, err := admin.GetDomainDispute(r.Context(), caller.actor, r.PathValue("dispute"))
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, res)
				return resultOK
			},
		},
		{
			Name: "domain_disputes.resolve", Method: "POST", Path: "/domain-disputes/{dispute}/resolve", Write: true,
			Permission: staff.PermDisputesResolve, Backing: rpcPrefix + "ResolveDomainDispute",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					justificationBody
					Decision string `json:"decision"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				dispute, err := admin.ResolveDomainDispute(r.Context(), caller.actor, r.PathValue("dispute"), body.Decision, body.justification())
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, &corev1.ResolveDomainDisputeResponse{Dispute: dispute})
				return resultOK
			},
		},
	}
}

func (h *Handler) billingRoutes() []Route {
	admin := h.opts.Admin
	return []Route{
		{
			Name: "billing.sync_payment_methods", Method: "POST", Path: "/billing/payment-methods/sync", Write: true,
			Permission: staff.PermBillingSync, Backing: rpcPrefix + "SyncBillingPaymentMethods",
			run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
				var body struct {
					justificationBody
					DryRun bool `json:"dry_run"`
				}
				if result := decodeBody(w, r, caller, &body); result != "" {
					return result
				}
				res, err := admin.SyncPaymentMethods(r.Context(), caller.actor, body.DryRun, body.justification())
				if err != nil {
					return failure(w, err, caller.requestID)
				}
				writeProto(w, http.StatusOK, res)
				return resultOK
			},
		},
	}
}

// justificationBody is the reason and ticket every write carries.
type justificationBody struct {
	Reason string `json:"reason"`
	Ticket string `json:"ticket"`
}

func (b justificationBody) justification() staff.Justification {
	return staff.Justification{Reason: b.Reason, Ticket: b.Ticket}
}

// organizationBody is the body of the organization lifecycle writes.
type organizationBody struct {
	justificationBody
	// Code is the suspension code (suspend only).
	Code string `json:"code"`
	// Plan is the plan name (plan only).
	Plan string `json:"plan"`
}

// organizationRoute builds one organization write. Every organization
// response of the core is {"organization": ...}, so one message encodes them all.
func organizationRoute(name, path string, permission staff.Permission, rpc string,
	do func(r *http.Request, caller *requestCall, body *organizationBody) (*corev1.Organization, error),
) Route {
	return Route{
		Name: name, Method: "POST", Path: path, Write: true, Permission: permission, Backing: rpcPrefix + rpc,
		run: func(w http.ResponseWriter, r *http.Request, caller *requestCall) string {
			var body organizationBody
			if result := decodeBody(w, r, caller, &body); result != "" {
				return result
			}
			org, err := do(r, caller, &body)
			if err != nil {
				return failure(w, err, caller.requestID)
			}
			writeProto(w, http.StatusOK, &corev1.SuspendOrganizationResponse{Organization: org})
			return resultOK
		},
	}
}

func createdStatus(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// decodeBody strictly decodes a JSON body of at most maxBodyBytes into dst.
// It writes the problem and returns the result class on failure.
func decodeBody(w http.ResponseWriter, r *http.Request, caller *requestCall, dst any) string {
	mediaType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if strings.TrimSpace(strings.ToLower(mediaType)) != "application/json" {
		writeProblem(w, http.StatusUnsupportedMediaType, reason.InvalidArgument, "Send the body as application/json.", "", caller.requestID)
		return resultInvalid
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil || decoder.More() {
		writeProblem(w, http.StatusBadRequest, reason.InvalidArgument, "The body must be one JSON object with the documented fields.", "", caller.requestID)
		return resultInvalid
	}
	return ""
}

func parseOptionalTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, &staff.InvalidError{Field: "expires_at", Message: "must be an RFC 3339 time such as 2027-01-31T00:00:00Z"}
	}
	return parsed, nil
}
