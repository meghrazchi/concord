package tools

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

type disputeOpenInput struct {
	Name    string `json:"name"`
	Contact string `json:"contact"`
	Confirm bool   `json:"confirm"`
}

type disputeOut struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at,omitempty"`
}

type disputeOpenOutput struct {
	Dispute disputeOut `json:"dispute"`
	Record  recordOut  `json:"record"`
}

// disputeOpenConfirmation always asks a human: the dispute reaches platform
// staff and names a contact.
func disputeOpenConfirmation(input json.RawMessage) string {
	var in disputeOpenInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "Open a dispute of this domain name? Concord staff will contact you and decide."
	}
	return fmt.Sprintf("Open a dispute of %s, saying it belongs to your organization? Concord staff will contact %s and decide.",
		truncate(in.Name, 253), truncate(in.Contact, 200))
}

func domainsDisputeOpen(client corev1connect.DomainServiceClient) Tool {
	return Tool{
		Name:  "domains.dispute_open",
		Title: "Dispute a domain name registered by another organization",
		Description: "Opens a dispute of a domain name that the user owns but another Concord organization registered " +
			"(creating the domain failed with DOMAIN_ALREADY_VERIFIED, or the name is taken). It returns the dispute " +
			"and an ownership record with a fresh token: tell the user to publish that record at _concord.<name> as " +
			"evidence and wait for Concord staff, who decide. The answer is the same for every name, so the dispute " +
			"reveals nothing about who has the name, and you must not guess or report who that is. It sends no mail " +
			"and needs the user's confirmation and a contact for staff. Repeating it for a name with an open dispute " +
			"returns that dispute. Fails with INVALID_ARGUMENT for a name that is already the user's domain or when " +
			"ten disputes are open.",
		Scope:        ScopeDNSWrite,
		Risk:         RiskWrite,
		InputSchema:  mustSchema("domains.dispute_open.input"),
		OutputSchema: mustSchema("domains.dispute_open.output"),
		Confirmation: disputeOpenConfirmation,
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in disputeOpenInput
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.OpenDomainDispute(ctx, coreRequest(call, &corev1.OpenDomainDisputeRequest{Name: in.Name, Contact: in.Contact}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			dispute := resp.Msg.GetDispute()
			return disputeOpenOutput{
				Dispute: disputeOut{
					ID: dispute.GetId(), Name: dispute.GetName(), Status: enumName(dispute.GetStatus().String(), "DOMAIN_DISPUTE_STATUS_"),
					CreatedAt: timeString(dispute.GetCreateTime()),
				},
				Record: toRecordOut(resp.Msg.GetRecord()),
			}, nil
		},
	}
}
