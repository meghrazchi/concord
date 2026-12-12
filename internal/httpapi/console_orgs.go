package httpapi

import (
	"net/http"
	"time"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// organizationJSON is an organization as its members see it.
type organizationJSON struct {
	ID              string     `json:"id"`
	Slug            string     `json:"slug"`
	Name            string     `json:"name"`
	TxBodyPurgeDays int32      `json:"tx_body_purge_days"`
	Suspended       bool       `json:"suspended"`
	PurgeAt         *time.Time `json:"purge_at"`
}

func organizationJSONOf(org *corev1.Organization) organizationJSON {
	return organizationJSON{
		ID: org.GetId(), Slug: org.GetSlug(), Name: org.GetName(), TxBodyPurgeDays: org.GetTxBodyPurgeDays(),
		Suspended: org.GetSuspended(), PurgeAt: ts(org.GetPurgeTime()),
	}
}

func (c *console) getOrg(w http.ResponseWriter, r *http.Request) {
	res, ok := consoleCall(c, w, r, &corev1.GetOrganizationRequest{
		SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
	}, c.orgs.GetOrganization)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, organizationJSONOf(res.GetOrganization()))
}

func (c *console) updateOrg(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name            *string `json:"name"`
		TxBodyPurgeDays *int32  `json:"tx_body_purge_days"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Name == nil && body.TxBodyPurgeDays == nil {
		invalid(w, r, "name", "send name or tx_body_purge_days.")
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.UpdateOrganizationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"),
		Name: body.Name, TxBodyPurgeDays: body.TxBodyPurgeDays,
	}, c.orgs.UpdateOrganization)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, organizationJSONOf(res.GetOrganization()))
}

// deleteOrg requests the deletion of an organization: the owner confirms
// with ?confirm=<slug>. It answers 202 with purge_at, the end of the 30-day
// grace period (docs/COMPLIANCE.md section 3).
func (c *console) deleteOrg(w http.ResponseWriter, r *http.Request) {
	confirm := r.URL.Query().Get("confirm")
	if confirm == "" {
		invalid(w, r, "confirm", "confirm must be the organization's slug.")
		return
	}
	res, ok := consoleCall(c, w, r, &corev1.DeleteOrganizationRequest{
		Client: clientInfo(r), SessionToken: sessionFrom(r.Context()), OrgId: r.PathValue("org"), ConfirmSlug: confirm,
	}, c.orgs.DeleteOrganization)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, organizationJSONOf(res.GetOrganization()))
}
