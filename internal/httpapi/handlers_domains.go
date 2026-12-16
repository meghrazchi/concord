package httpapi

import (
	"net/http"
	"strings"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

const maxDomainName = 253

type domainJSON struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	DKIMMode   string  `json:"dkim_mode"`
	CreatedAt  *string `json:"created_at"`
	VerifiedAt *string `json:"verified_at"`
	// TrackingEnabled is whether click and open tracking is on (off by
	// default); TrackingCertificateReady is whether the certificate of
	// links.<domain> is installed, which tracking needs.
	TrackingEnabled          bool `json:"tracking_enabled"`
	TrackingCertificateReady bool `json:"tracking_certificate_ready"`
	// BIMILogoURL and BIMICertificateURL are the domain's BIMI settings
	// (empty when not set); the DNS plan carries the record once DMARC is
	// enforced.
	BIMILogoURL        string `json:"bimi_logo_url"`
	BIMICertificateURL string `json:"bimi_certificate_url"`
	// OwnershipInherited is whether a verified parent domain of the
	// organization satisfies the ownership record; PausedReason is
	// "ownership_lost" for a domain Concord paused because the ownership
	// record stayed missing, and empty otherwise.
	OwnershipInherited bool   `json:"ownership_inherited"`
	PausedReason       string `json:"paused_reason"`
}

func toDomain(d *corev1.Domain) domainJSON {
	return domainJSON{
		ID: d.GetId(), Name: d.GetName(), Status: enumName(d.GetStatus().String(), "DOMAIN_STATUS_"),
		DKIMMode: enumName(d.GetDkimMode().String(), "DKIM_MODE_"), CreatedAt: rfc3339(d.GetCreateTime()), VerifiedAt: rfc3339(d.GetVerifyTime()),
		TrackingEnabled: d.GetTrackingEnabled(), TrackingCertificateReady: d.GetTrackingCertificateReady(),
		BIMILogoURL: d.GetBimiLogoUrl(), BIMICertificateURL: d.GetBimiCertificateUrl(),
		OwnershipInherited: d.GetOwnershipInherited(), PausedReason: d.GetPausedReason(),
	}
}

type dnsRecordJSON struct {
	Purpose  string `json:"purpose"`
	Type     string `json:"type"`
	Name     string `json:"name"`
	Value    string `json:"value"`
	Priority uint32 `json:"priority"`
	TTL      uint32 `json:"ttl"`
	Required bool   `json:"required"`
}

func toRecord(rc *corev1.DNSRecord) dnsRecordJSON {
	return dnsRecordJSON{
		Purpose: enumName(rc.GetPurpose().String(), "DNS_RECORD_PURPOSE_"),
		Type:    strings.ToUpper(enumName(rc.GetType().String(), "DNS_RECORD_TYPE_")),
		Name:    rc.GetName(), Value: rc.GetValue(), Priority: rc.GetPriority(), TTL: rc.GetTtl(), Required: rc.GetRequired(),
	}
}

type createDomainRequest struct {
	Name string `json:"name"`
}

type createDomainResponse struct {
	domainJSON
	Records []dnsRecordJSON `json:"records"`
}

func (a *API) createDomain(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	key, ok := idempotencyKey(w, r, true)
	if !ok {
		return
	}
	var in createDomainRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Name == "" || len(in.Name) > maxDomainName || !printableASCII(in.Name) {
		invalid(w, r, "name", "name must be a domain name such as example.com.")
		return
	}
	res, ok := call(a, w, r, &corev1.CreateDomainRequest{Name: in.Name, IdempotencyKey: key}, a.domains.CreateDomain)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusCreated, createDomainResponse{
		domainJSON: toDomain(res.GetDomain()), Records: mapSlice(res.GetRecords(), toRecord),
	})
}

func (a *API) listDomains(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	limit, cursor, ok := pageParams(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.ListDomainsRequest{
		Page: &corev1.PageRequest{PageSize: limit, PageToken: cursor},
	}, a.domains.ListDomains)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, newPage(mapSlice(res.GetDomains(), toDomain), res.GetPage().GetNextPageToken()))
}

func (a *API) getDomain(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetDomainRequest{DomainId: id}, a.domains.GetDomain)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toDomain(res.GetDomain()))
}

type updateDomainRequest struct {
	Paused          *bool   `json:"paused"`
	DKIMMode        *string `json:"dkim_mode"`
	TrackingEnabled *bool   `json:"tracking_enabled"`
	// BIMILogoURL and BIMICertificateURL set the BIMI URLs; an empty string
	// removes one.
	BIMILogoURL        *string `json:"bimi_logo_url"`
	BIMICertificateURL *string `json:"bimi_certificate_url"`
}

// dkimModeEnum maps the JSON dkim_mode values to the wire enum.
var dkimModeEnum = map[string]corev1.DKIMMode{
	"direct":    corev1.DKIMMode_DKIM_MODE_DIRECT,
	"delegated": corev1.DKIMMode_DKIM_MODE_DELEGATED,
}

func (a *API) updateDomain(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in updateDomainRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Paused == nil && in.DKIMMode == nil && in.TrackingEnabled == nil && in.BIMILogoURL == nil && in.BIMICertificateURL == nil {
		invalid(w, r, "paused", "send paused (true pauses sending from the domain, false resumes it), dkim_mode (direct or delegated), tracking_enabled, bimi_logo_url or bimi_certificate_url.")
		return
	}
	req := &corev1.UpdateDomainRequest{
		DomainId: id, Paused: in.Paused, TrackingEnabled: in.TrackingEnabled,
		BimiLogoUrl: in.BIMILogoURL, BimiCertificateUrl: in.BIMICertificateURL,
	}
	if in.DKIMMode != nil {
		mode, known := dkimModeEnum[*in.DKIMMode]
		if !known {
			invalid(w, r, "dkim_mode", "dkim_mode must be direct or delegated.")
			return
		}
		req.DkimMode = &mode
	}
	res, ok := call(a, w, r, req, a.domains.UpdateDomain)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, toDomain(res.GetDomain()))
}

func (a *API) deleteDomain(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := call(a, w, r, &corev1.DeleteDomainRequest{DomainId: id}, a.domains.DeleteDomain); !ok {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) getDNSPlan(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetDNSPlanRequest{DomainId: id}, a.domains.GetDNSPlan)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Records []dnsRecordJSON `json:"records"`
		// BIMINotice says why the plan has no BIMI record although the
		// domain has a BIMI logo URL; empty otherwise.
		BIMINotice string `json:"bimi_notice"`
	}{mapSlice(res.GetRecords(), toRecord), res.GetBimiNotice()})
}

type dnsCheckJSON struct {
	Record    dnsRecordJSON `json:"record"`
	Status    string        `json:"status"`
	Observed  []string      `json:"observed"`
	Fix       string        `json:"fix"`
	CheckedAt *string       `json:"checked_at"`
}

func (a *API) verifyDomain(w http.ResponseWriter, r *http.Request) {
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
	res, ok := call(a, w, r, &corev1.VerifyDomainRequest{DomainId: id, IdempotencyKey: key}, a.domains.VerifyDomain)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusOK, struct {
		Domain domainJSON     `json:"domain"`
		Checks []dnsCheckJSON `json:"checks"`
	}{
		Domain: toDomain(res.GetDomain()),
		Checks: mapSlice(res.GetChecks(), toCheck),
	})
}

func toCheck(c *corev1.DNSRecordCheck) dnsCheckJSON {
	obs := c.GetObservedValues()
	if obs == nil {
		obs = []string{}
	}
	return dnsCheckJSON{
		Record: toRecord(c.GetRecord()), Status: enumName(c.GetStatus().String(), "DNS_CHECK_STATUS_"),
		Observed: obs, Fix: c.GetFix(), CheckedAt: rfc3339(c.GetCheckTime()),
	}
}

type dkimKeyJSON struct {
	Selector    string  `json:"selector"`
	Algorithm   string  `json:"algorithm"`
	Status      string  `json:"status"`
	CreatedAt   *string `json:"created_at"`
	ActivatedAt *string `json:"activated_at"`
	RetiredAt   *string `json:"retired_at"`
}

func toDKIMKey(k *corev1.DKIMKey) dkimKeyJSON {
	return dkimKeyJSON{
		Selector: k.GetSelector(), Algorithm: k.GetAlgorithm(), Status: enumName(k.GetStatus().String(), "DKIM_KEY_STATUS_"),
		CreatedAt: rfc3339(k.GetCreateTime()), ActivatedAt: rfc3339(k.GetActivateTime()), RetiredAt: rfc3339(k.GetRetireTime()),
	}
}

// rotateDKIM starts a DKIM key rotation; 202 because it completes later,
// once the pending records are published.
func (a *API) rotateDKIM(w http.ResponseWriter, r *http.Request) {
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
	res, ok := call(a, w, r, &corev1.RotateDKIMRequest{DomainId: id, IdempotencyKey: key}, a.domains.RotateDKIM)
	if !ok {
		return
	}
	writeJSON(w, r, http.StatusAccepted, struct {
		Domain   domainJSON      `json:"domain"`
		DKIMKeys []dkimKeyJSON   `json:"dkim_keys"`
		Records  []dnsRecordJSON `json:"records"`
	}{
		Domain: toDomain(res.GetDomain()), DKIMKeys: mapSlice(res.GetKeys(), toDKIMKey),
		Records: mapSlice(res.GetRecords(), toRecord),
	})
}

type openDisputeRequest struct {
	Name    string `json:"name"`
	Contact string `json:"contact"`
}

type disputeJSON struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	CreatedAt  *string `json:"created_at"`
	ResolvedAt *string `json:"resolved_at"`
}

// maxDisputeContact mirrors model.MaxDisputeContactLen.
const maxDisputeContact = 1000

// openDomainDispute opens a dispute of a domain name and returns the
// ownership record to publish as evidence.
func (a *API) openDomainDispute(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	var in openDisputeRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Name == "" || len(in.Name) > maxDomainName || !printableASCII(in.Name) {
		invalid(w, r, "name", "name must be a domain name such as example.com.")
		return
	}
	if strings.TrimSpace(in.Contact) == "" || len(in.Contact) > maxDisputeContact {
		invalid(w, r, "contact", "contact is required and at most 1000 bytes: how Concord staff reach your organization.")
		return
	}
	res, ok := call(a, w, r, &corev1.OpenDomainDisputeRequest{Name: in.Name, Contact: in.Contact}, a.domains.OpenDomainDispute)
	if !ok {
		return
	}
	d := res.GetDispute()
	writeJSON(w, r, http.StatusCreated, struct {
		disputeJSON
		Record dnsRecordJSON `json:"record"`
	}{
		disputeJSON: disputeJSON{
			ID: d.GetId(), Name: d.GetName(), Status: enumName(d.GetStatus().String(), "DOMAIN_DISPUTE_STATUS_"),
			CreatedAt: rfc3339(d.GetCreateTime()), ResolvedAt: rfc3339(d.GetResolveTime()),
		},
		Record: toRecord(res.GetRecord()),
	})
}
