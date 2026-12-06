package httpapi

import (
	"net/http"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// Shape limits of a connect request; the core and the provider driver
// decide which fields are acceptable.
const (
	maxProviderNameLen    = 32
	maxCredentialFields   = 8
	maxCredentialNameLen  = 64
	maxCredentialValueLen = 1024
)

type dnsCredentialFieldJSON struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

type dnsProviderJSON struct {
	Name   string                   `json:"name"`
	Title  string                   `json:"title"`
	Fields []dnsCredentialFieldJSON `json:"fields"`
}

func toDNSProvider(p *corev1.DNSProvider) dnsProviderJSON {
	return dnsProviderJSON{
		Name: p.GetName(), Title: p.GetTitle(),
		Fields: mapSlice(p.GetFields(), func(f *corev1.DNSCredentialField) dnsCredentialFieldJSON {
			return dnsCredentialFieldJSON{Name: f.GetName(), Description: f.GetDescription(), Required: f.GetRequired()}
		}),
	}
}

// dnsConnectionJSON never has credentials: they are write-only.
type dnsConnectionJSON struct {
	ID            string  `json:"id"`
	DomainID      string  `json:"domain_id"`
	Provider      string  `json:"provider"`
	Zone          string  `json:"zone"`
	Status        string  `json:"status"`
	LastError     *string `json:"last_error"`
	LastAppliedAt *string `json:"last_applied_at"`
	CreatedAt     *string `json:"created_at"`
	UpdatedAt     *string `json:"updated_at"`
}

func toDNSConnection(c *corev1.DNSProviderConnection) dnsConnectionJSON {
	var lastErr *string
	if c.GetLastError() != corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED {
		lastErr = nonEmpty(enumName(c.GetLastError().String(), "DNS_PROVIDER_ERROR_"))
	}
	return dnsConnectionJSON{
		ID: c.GetId(), DomainID: c.GetDomainId(), Provider: c.GetProvider(), Zone: c.GetZone(),
		Status: enumName(c.GetStatus().String(), "DNS_CONNECTION_STATUS_"), LastError: lastErr,
		LastAppliedAt: rfc3339(c.GetLastApplyTime()), CreatedAt: rfc3339(c.GetCreateTime()), UpdatedAt: rfc3339(c.GetUpdateTime()),
	}
}

type connectDNSRequest struct {
	Provider    string            `json:"provider"`
	Zone        string            `json:"zone"`
	Credentials map[string]string `json:"credentials"`
}

// validateConnect checks the shape of a connect request. Messages never
// echo a credential value.
func validateConnect(in *connectDNSRequest) (field, msg string) {
	switch {
	case in.Provider == "" || len(in.Provider) > maxProviderNameLen || !printableASCII(in.Provider):
		return "provider", "provider is required: a name from GET /v1/dns-providers."
	case len(in.Zone) > maxDomainName || (in.Zone != "" && !printableASCII(in.Zone)):
		return "zone", "zone must be a domain name such as example.com, or omitted."
	case len(in.Credentials) == 0 || len(in.Credentials) > maxCredentialFields:
		return "credentials", "credentials must hold the provider's credential fields (see GET /v1/dns-providers)."
	}
	if msg := validateCredentials(in.Credentials); msg != "" {
		return "credentials", msg
	}
	return "", ""
}

// validateCredentials returns why credentials are malformed (empty when
// they are not), without echoing a value.
func validateCredentials(creds map[string]string) string {
	for k, v := range creds {
		if k == "" || len(k) > maxCredentialNameLen || !printableASCII(k) {
			return "a credential field name is empty or malformed."
		}
		if v == "" || len(v) > maxCredentialValueLen || !printableASCII(v) {
			return "a credential value is empty, too long or contains characters other than printable ASCII."
		}
	}
	return ""
}

func (a *API) listDNSProviders(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	res, ok := call(a, w, r, &corev1.ListDNSProvidersRequest{}, a.dnsProviders.ListDNSProviders)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetProviders(), toDNSProvider), ""))
}

func (a *API) listDNSConnections(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListDNSProviderConnectionsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.dnsProviders.ListDNSProviderConnections)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetConnections(), toDNSConnection), res.GetPage().GetNextPageToken()))
}

func (a *API) connectDNSProvider(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in connectDNSRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Zone = strings.TrimSpace(in.Zone)
	if field, msg := validateConnect(&in); field != "" {
		invalid(w, r, field, msg)
		return
	}
	res, ok := call(a, w, r, &corev1.ConnectDNSProviderRequest{
		DomainId: id, Provider: in.Provider, Zone: in.Zone, Credentials: in.Credentials, IdempotencyKey: key,
	}, a.dnsProviders.ConnectDNSProvider)
	clear(in.Credentials)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, toDNSConnection(res.GetConnection()))
}

func (a *API) getDNSConnection(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetDNSProviderConnectionRequest{DomainId: id}, a.dnsProviders.GetDNSProviderConnection)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toDNSConnection(res.GetConnection()))
}

func (a *API) deleteDNSConnection(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteDNSProviderConnectionRequest{DomainId: id, IdempotencyKey: key}, a.dnsProviders.DeleteDNSProviderConnection); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type applyDNSRequest struct {
	DryRun bool `json:"dry_run"`
}

type dnsApplyChangeJSON struct {
	Record   dnsRecordJSON `json:"record"`
	Action   string        `json:"action"`
	Previous []string      `json:"previous"`
	Reason   *string       `json:"reason"`
	Detail   *string       `json:"detail"`
}

func toApplyChange(c *corev1.DNSApplyChange) dnsApplyChangeJSON {
	prev := c.GetPreviousValues()
	if prev == nil {
		prev = []string{}
	}
	return dnsApplyChangeJSON{
		Record: toRecord(c.GetRecord()), Action: enumName(c.GetAction().String(), "DNS_APPLY_ACTION_"),
		Previous: prev, Reason: nonEmpty(c.GetReason()), Detail: nonEmpty(c.GetDetail()),
	}
}

func (a *API) applyDNSPlan(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	key, ok := idempotencyKey(w, r, false)
	if !ok {
		return
	}
	var in applyDNSRequest
	if r.ContentLength != 0 && !decodeJSON(w, r, &in) {
		return
	}
	res, ok := call(a, w, r, &corev1.ApplyDNSPlanRequest{DomainId: id, DryRun: in.DryRun, IdempotencyKey: key}, a.dnsProviders.ApplyDNSPlan)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Domain     domainJSON           `json:"domain"`
		Connection dnsConnectionJSON    `json:"connection"`
		DryRun     bool                 `json:"dry_run"`
		Changes    []dnsApplyChangeJSON `json:"changes"`
		Checks     []dnsCheckJSON       `json:"checks"`
	}{
		Domain: toDomain(res.GetDomain()), Connection: toDNSConnection(res.GetConnection()), DryRun: res.GetDryRun(),
		Changes: mapSlice(res.GetChanges(), toApplyChange), Checks: mapSlice(res.GetChecks(), toCheck),
	})
}
