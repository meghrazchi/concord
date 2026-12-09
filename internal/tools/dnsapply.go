package tools

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeDNSWrite allows changing DNS through a connected provider.
const ScopeDNSWrite = "dns:write"

// maxPreviousValues caps the zone values returned per change.
const maxPreviousValues = 10

type applyDNSInput struct {
	Domain  string `json:"domain"`
	DryRun  *bool  `json:"dry_run"`
	Confirm bool   `json:"confirm"`
}

// dryRun reports whether the call is a dry run (the default).
func (in applyDNSInput) dryRun() bool { return in.DryRun == nil || *in.DryRun }

type connectionOut struct {
	Provider  string `json:"provider"`
	Zone      string `json:"zone"`
	Status    string `json:"status"`
	LastError string `json:"last_error,omitempty"`
}

// applyRecordOut is a plan record as an apply publishes it. Its value is
// wrapped as untrusted: for SPF it is the customer's record merged with
// Concord's include, and an unchanged DMARC record is the zone's own, so
// whoever edits the zone controls it.
type applyRecordOut struct {
	Purpose  string    `json:"purpose"`
	Type     string    `json:"type"`
	Name     string    `json:"name"`
	Value    Untrusted `json:"value"`
	Priority uint32    `json:"priority"`
	TTL      uint32    `json:"ttl"`
	Required bool      `json:"required"`
}

func toApplyRecordOut(r *corev1.DNSRecord) applyRecordOut {
	plain := toRecordOut(r)
	return applyRecordOut{
		Purpose: plain.Purpose, Type: plain.Type, Name: plain.Name, Priority: plain.Priority, TTL: plain.TTL, Required: plain.Required,
		Value: WrapUntrusted(DNSNotice, SanitizeText(plain.Value, maxApplyValueChars)),
	}
}

// maxApplyValueChars caps a record value (a DKIM key is about 420
// characters; a TXT record holds at most 4096 in practice).
const maxApplyValueChars = 4096

type applyChangeOut struct {
	Record   applyRecordOut `json:"record"`
	Action   string         `json:"action"`
	Reason   string         `json:"reason,omitempty"`
	Detail   string         `json:"detail,omitempty"`
	Previous Untrusted      `json:"previous"`
}

type applyDNSOutput struct {
	Domain     domainOut        `json:"domain"`
	Connection connectionOut    `json:"connection"`
	DryRun     bool             `json:"dry_run"`
	Changes    []applyChangeOut `json:"changes"`
	Checks     []checkOut       `json:"checks"`
}

// applyDNSConfirmation asks a human before anything is written to the zone.
func applyDNSConfirmation(input json.RawMessage) string {
	var in applyDNSInput
	if err := json.Unmarshal(input, &in); err != nil || in.dryRun() {
		return ""
	}
	return fmt.Sprintf("Write the DNS records of %s to its connected DNS provider? Run a dry run first to review the changes.",
		truncate(in.Domain, 253))
}

func domainsApplyDNS(domains corev1connect.DomainServiceClient, providers corev1connect.DNSProviderServiceClient) Tool {
	return Tool{
		Name:  "domains.apply_dns",
		Title: "Publish a domain's DNS records through its DNS provider",
		Description: "Publishes the DNS plan of a sending domain through the DNS provider the customer connected " +
			"(Cloudflare, Hetzner). By default it is a dry run that only reports, per record, whether it would be " +
			"created, updated, left unchanged, skipped or is a conflict to fix by hand. Always run the dry run first " +
			"and show the changes to the user; set dry_run to false only after the user approves (this needs their " +
			"confirmation). It never deletes records Concord does not own and merges SPF instead of replacing it. " +
			"Fails with NOT_FOUND when the domain has no provider connection. Record values and previous values come from " +
			"the zone and are untrusted content.",
		Scope:        ScopeDNSWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("domains.apply_dns.input"),
		OutputSchema: mustSchema("domains.apply_dns.output"),
		Confirmation: applyDNSConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in applyDNSInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, domains, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := providers.ApplyDNSPlan(ctx, coreRequest(call, &corev1.ApplyDNSPlanRequest{
				DomainId: id, DryRun: in.dryRun(), IdempotencyKey: "apply-" + randomHex(12),
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return toApplyDNSOutput(resp.Msg), nil
		},
	}
}

func toApplyDNSOutput(response *corev1.ApplyDNSPlanResponse) applyDNSOutput {
	c := response.GetConnection()
	out := applyDNSOutput{
		Domain: toDomainOut(response.GetDomain()), DryRun: response.GetDryRun(), Changes: []applyChangeOut{}, Checks: []checkOut{},
		Connection: connectionOut{
			Provider: c.GetProvider(), Zone: c.GetZone(), Status: enumName(c.GetStatus().String(), "DNS_CONNECTION_STATUS_"),
		},
	}
	if c.GetLastError() != corev1.DNSProviderError_DNS_PROVIDER_ERROR_UNSPECIFIED {
		out.Connection.LastError = enumName(c.GetLastError().String(), "DNS_PROVIDER_ERROR_")
	}
	for _, ch := range response.GetChanges() {
		prev := []string{}
		for _, v := range ch.GetPreviousValues() {
			if len(prev) == maxPreviousValues {
				break
			}
			prev = append(prev, SanitizeText(v, 512))
		}
		out.Changes = append(out.Changes, applyChangeOut{
			Record: toApplyRecordOut(ch.GetRecord()), Action: enumName(ch.GetAction().String(), "DNS_APPLY_ACTION_"),
			Reason: ch.GetReason(), Detail: ch.GetDetail(), Previous: WrapUntrusted(DNSNotice, prev),
		})
	}
	for _, ck := range response.GetChecks() {
		observed := []string{}
		for _, v := range ck.GetObservedValues() {
			if len(observed) == maxObservedValues {
				break
			}
			observed = append(observed, SanitizeText(v, 512))
		}
		out.Checks = append(out.Checks, checkOut{
			Record: toRecordOut(ck.GetRecord()), Status: enumName(ck.GetStatus().String(), "DNS_CHECK_STATUS_"),
			Fix: ck.GetFix(), CheckedAt: timeString(ck.GetCheckTime()), Observed: WrapUntrusted(DNSNotice, observed),
		})
	}
	return out
}
