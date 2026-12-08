package tools

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

type rotateDKIMInput struct {
	Domain  string `json:"domain"`
	Confirm bool   `json:"confirm"`
}

type dkimKeyOut struct {
	Selector    string `json:"selector"`
	Algorithm   string `json:"algorithm"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at,omitempty"`
	ActivatedAt string `json:"activated_at,omitempty"`
	RetiredAt   string `json:"retired_at,omitempty"`
}

type rotateDKIMOutput struct {
	Domain   domainOut    `json:"domain"`
	DKIMKeys []dkimKeyOut `json:"dkim_keys"`
	Records  []recordOut  `json:"records"`
}

// rotateDKIMConfirmation always asks a human: a rotation replaces the
// domain's signing keys and, without a provider connection, needs the user
// to publish new DNS records.
func rotateDKIMConfirmation(input json.RawMessage) string {
	var in rotateDKIMInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "Rotate this domain's DKIM signing keys now? New DNS records must be published before the new keys sign."
	}
	return fmt.Sprintf("Rotate the DKIM signing keys of %s now? New DNS records must be published before the new keys sign.",
		truncate(in.Domain, 253))
}

func domainsRotateDKIM(client corev1connect.DomainServiceClient) Tool {
	return Tool{
		Name:  "domains.rotate_dkim",
		Title: "Rotate a domain's DKIM signing keys",
		Description: "Starts a DKIM key rotation of a verified sending domain now, for example when a key may have " +
			"leaked. Concord already rotates every 90 days on its own, so use this only when the user asks for it. " +
			"It adds new RSA and Ed25519 keys under a new selector in status pending and returns the domain's keys " +
			"and DNS plan with the new records. With a connected DNS provider Concord publishes them; otherwise tell " +
			"the user to publish the pending DKIM records from the plan. The old keys keep signing until the new " +
			"records verify (twice, hours apart), then retire. It never sends mail and needs the user's " +
			"confirmation. Fails with ALREADY_EXISTS while a rotation is in progress and DOMAIN_NOT_VERIFIED for a " +
			"domain that is not verified.",
		Scope:        ScopeDNSWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("domains.rotate_dkim.input"),
		OutputSchema: mustSchema("domains.rotate_dkim.output"),
		Confirmation: rotateDKIMConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in rotateDKIMInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			id, err := resolveDomainID(ctx, client, call, in.Domain)
			if err != nil {
				return nil, err
			}
			resp, err := client.RotateDKIM(ctx, coreRequest(call, &corev1.RotateDKIMRequest{
				DomainId: id, IdempotencyKey: "rotate-" + randomHex(12),
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			return toRotateDKIMOutput(resp.Msg), nil
		},
	}
}

func toRotateDKIMOutput(m *corev1.RotateDKIMResponse) rotateDKIMOutput {
	out := rotateDKIMOutput{Domain: toDomainOut(m.GetDomain()), DKIMKeys: []dkimKeyOut{}, Records: []recordOut{}}
	for _, k := range m.GetKeys() {
		out.DKIMKeys = append(out.DKIMKeys, dkimKeyOut{
			Selector: k.GetSelector(), Algorithm: k.GetAlgorithm(), Status: enumName(k.GetStatus().String(), "DKIM_KEY_STATUS_"),
			CreatedAt: timeString(k.GetCreateTime()), ActivatedAt: timeString(k.GetActivateTime()), RetiredAt: timeString(k.GetRetireTime()),
		})
	}
	for _, r := range m.GetRecords() {
		out.Records = append(out.Records, toRecordOut(r))
	}
	return out
}
