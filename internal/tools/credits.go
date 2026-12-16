package tools

import (
	"context"
	"encoding/json"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// The credits tool lets an agent read the organization's credit balance
// (ADR-027 credits and gift credits, docs/MCP_AND_TOOLS.md). No tool writes
// credits: gifts and reversals are staff actions and purchases enter the
// ledger from the billing provider's confirmed payment.

// ScopeCreditsRead is the scope of credits.get.
const ScopeCreditsRead = "credits:read"

type creditsOutput struct {
	Balance          int64  `json:"balance"`
	Currency         string `json:"currency"`
	NextExpiryAt     string `json:"next_expiry_at,omitempty"`
	NextExpiryAmount int64  `json:"next_expiry_amount"`
}

func creditsGet(client corev1connect.CreditServiceClient) Tool {
	return Tool{
		Name:  "credits.get",
		Title: "Get the organization's credit balance",
		Description: "Returns your organization's credit balance in the smallest unit of its currency (cents for USD " +
			"or EUR), the currency, and when and how much unused gift credit expires next. The balance is derived " +
			"from an append-only ledger. You can only read credits: they are added by staff or by a confirmed " +
			"payment, and no tool changes them. Read-only.",
		Scope:        ScopeCreditsRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("credits.get.input"),
		OutputSchema: mustSchema("credits.get.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct{}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.GetCredits(ctx, coreRequest(call, &corev1.GetCreditsRequest{}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			m := resp.Msg
			return creditsOutput{
				Balance: m.GetBalance(), Currency: m.GetCurrency(),
				NextExpiryAt: timeString(m.GetNextExpiryTime()), NextExpiryAmount: m.GetNextExpiryAmount(),
			}, nil
		},
	}
}
