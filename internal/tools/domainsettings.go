package tools

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// Values of the dkim_mode argument and output field.
const (
	dkimModeDirect    = "direct"
	dkimModeDelegated = "delegated"
)

// domainSettingsOut is a domain with the settings an agent can read and
// change: how its DKIM keys are published and whether click and open
// tracking is on.
type domainSettingsOut struct {
	ID                       string `json:"id"`
	Name                     string `json:"name"`
	Status                   string `json:"status"`
	DKIMMode                 string `json:"dkim_mode"`
	TrackingEnabled          bool   `json:"tracking_enabled"`
	TrackingCertificateReady bool   `json:"tracking_certificate_ready"`
	BIMILogoURL              string `json:"bimi_logo_url"`
	BIMICertificateURL       string `json:"bimi_certificate_url"`
	CreatedAt                string `json:"created_at,omitempty"`
	VerifiedAt               string `json:"verified_at,omitempty"`
}

func toDomainSettingsOut(d *corev1.Domain) domainSettingsOut {
	return domainSettingsOut{
		ID: d.GetId(), Name: d.GetName(), Status: enumName(d.GetStatus().String(), "DOMAIN_STATUS_"),
		DKIMMode:        enumName(d.GetDkimMode().String(), "DKIM_MODE_"),
		TrackingEnabled: d.GetTrackingEnabled(), TrackingCertificateReady: d.GetTrackingCertificateReady(),
		BIMILogoURL: d.GetBimiLogoUrl(), BIMICertificateURL: d.GetBimiCertificateUrl(),
		CreatedAt: timeString(d.GetCreateTime()), VerifiedAt: timeString(d.GetVerifyTime()),
	}
}

// ---- domains.get ----

func domainsGet(client corev1connect.DomainServiceClient) Tool {
	return Tool{
		Name:  "domains.get",
		Title: "Get a domain and its settings",
		Description: "Returns one sending domain of your organization: its status, how its DKIM keys are published " +
			"(dkim_mode direct: the customer publishes each key as a TXT record; delegated: the customer " +
			"publishes one CNAME per selector once and Concord publishes and rotates the keys), whether click and " +
			"open tracking is on (tracking_enabled) and whether the links.<domain> certificate tracking needs is " +
			"installed (tracking_certificate_ready), and its BIMI logo and certificate URLs. Use it before changing a setting with domains.update_settings. " +
			"It changes nothing. Fails with NOT_FOUND for an unknown domain.",
		Scope:        ScopeDNSRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("domains.get.input"),
		OutputSchema: mustSchema("domains.get.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in domainInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, client, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.GetDomain(ctx, coreRequest(call, &corev1.GetDomainRequest{DomainId: id}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return struct {
				Domain domainSettingsOut `json:"domain"`
			}{toDomainSettingsOut(resp.Msg.GetDomain())}, nil
		},
	}
}

// ---- domains.update_settings ----

type updateDomainSettingsInput struct {
	Domain          string  `json:"domain"`
	DKIMMode        *string `json:"dkim_mode"`
	TrackingEnabled *bool   `json:"tracking_enabled"`
	// BIMILogoURL and BIMICertificateURL set the BIMI URLs; an empty string
	// removes one.
	BIMILogoURL        *string `json:"bimi_logo_url"`
	BIMICertificateURL *string `json:"bimi_certificate_url"`
	Confirm            bool    `json:"confirm"`
}

type updateDomainSettingsOutput struct {
	Domain   domainSettingsOut `json:"domain"`
	NextStep string            `json:"next_step,omitempty"`
}

// dkimModeNextStep tells the agent what the customer must do after a DKIM
// mode switch: the DNS plan changed at once and the old records no longer
// apply.
const dkimModeNextStep = "The DNS plan changed. Call domains.get_dns_plan and have the customer publish the DKIM " +
	"records it now lists (one CNAME per selector for delegated, TXT records for direct), then call domains.verify_dns. " +
	"Until then the domain can show degraded_dns."

// dkimModeEnum maps the dkim_mode argument to the wire enum.
func dkimModeEnum(mode string) (corev1.DKIMMode, bool) {
	switch mode {
	case dkimModeDirect:
		return corev1.DKIMMode_DKIM_MODE_DIRECT, true
	case dkimModeDelegated:
		return corev1.DKIMMode_DKIM_MODE_DELEGATED, true
	}
	return corev1.DKIMMode_DKIM_MODE_UNSPECIFIED, false
}

// updateDomainSettingsValidate requires at least one setting: the schema
// cannot express "one of" in the export formats.
func updateDomainSettingsValidate(input json.RawMessage) error {
	var in updateDomainSettingsInput
	if err := decodeInput(input, &in); err != nil {
		return err
	}
	if in.DKIMMode == nil && in.TrackingEnabled == nil && in.BIMILogoURL == nil && in.BIMICertificateURL == nil {
		return NewToolError(ReasonInvalidArgument, "Provide dkim_mode, tracking_enabled, bimi_logo_url or bimi_certificate_url.")
	}
	return nil
}

// updateDomainSettingsConfirmation asks a human before a DKIM mode switch
// (it changes the DNS the customer must publish at once) and before tracking
// is turned on (it rewrites links and adds an open pixel). Turning tracking
// off needs none.
func updateDomainSettingsConfirmation(input json.RawMessage) string {
	var in updateDomainSettingsInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "Change this domain's DKIM mode or tracking setting now? A DKIM mode switch changes the DNS records the customer must publish."
	}
	domain := truncate(in.Domain, 253)
	switch {
	case in.DKIMMode != nil:
		return fmt.Sprintf("Switch the DKIM mode of %s to %s now? Its DNS plan changes at once and the domain can degrade until the "+
			"customer publishes the new DKIM records.", domain, truncate(*in.DKIMMode, 16))
	case in.TrackingEnabled != nil && *in.TrackingEnabled:
		return fmt.Sprintf("Turn click and open tracking on for %s? Its mail then carries rewritten links and an open pixel.", domain)
	}
	return ""
}

func domainsUpdateSettings(client corev1connect.DomainServiceClient) Tool {
	return Tool{
		Name:  "domains.update_settings",
		Title: "Change a domain's DKIM mode, tracking or BIMI setting",
		Description: "Changes how a sending domain's DKIM keys are published (dkim_mode), whether click and open " +
			"tracking is on (tracking_enabled) and the BIMI logo and certificate URLs (bimi_logo_url, " +
			"bimi_certificate_url: https URLs on a public host, an empty string removes one; Concord does not fetch " +
			"them, and the DNS plan carries the BIMI record only once the domain's DMARC is enforced); set any of " +
			"them. Switching dkim_mode changes the DNS plan at once: " +
			"delegated replaces each DKIM TXT record with one CNAME into Concord's zone and direct does the reverse, " +
			"so the domain can degrade until the customer publishes the new records; the result's next_step says " +
			"what to do. Use it only when the user asks, and read the current values with domains.get first. " +
			"Turning tracking on needs the links.<domain> CNAME verified and its certificate installed. A DKIM " +
			"mode switch and turning tracking on need the user's confirmation. It never sends mail. Fails with " +
			"INVALID_ARGUMENT when delegated DKIM is not available and TRACKING_NOT_READY when the tracking host or " +
			"certificate is not ready yet.",
		Scope:        ScopeDNSWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("domains.update_settings.input"),
		OutputSchema: mustSchema("domains.update_settings.output"),
		Validate:     updateDomainSettingsValidate,
		Confirmation: updateDomainSettingsConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in updateDomainSettingsInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, client, call, in.Domain)
			if err != nil {
				return nil, err
			}
			req := &corev1.UpdateDomainRequest{
				DomainId: id, TrackingEnabled: in.TrackingEnabled,
				BimiLogoUrl: in.BIMILogoURL, BimiCertificateUrl: in.BIMICertificateURL,
			}
			if in.DKIMMode != nil {
				mode, ok := dkimModeEnum(*in.DKIMMode)
				if !ok {
					return nil, NewToolError(ReasonInvalidArgument, "dkim_mode must be direct or delegated.")
				}
				req.DkimMode = &mode
			}
			resp, err := client.UpdateDomain(ctx, coreRequest(call, req))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			out := updateDomainSettingsOutput{Domain: toDomainSettingsOut(resp.Msg.GetDomain())}
			if in.DKIMMode != nil {
				out.NextStep = dkimModeNextStep
			}
			return out, nil
		},
	}
}
