package tools

import (
	"context"
	"encoding/json"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
)

// ScopeUsageRead is the scope of usage.get.
const ScopeUsageRead = "usage:read"

type usageCountersOut struct {
	Messages   int64 `json:"messages"`
	Accepted   int64 `json:"accepted"`
	Rejected   int64 `json:"rejected"`
	Suppressed int64 `json:"suppressed"`
	SizeBytes  int64 `json:"size_bytes"`
	Sent       int64 `json:"sent"`
	Delivered  int64 `json:"delivered"`
	Deferred   int64 `json:"deferred"`
	Bounced    int64 `json:"bounced"`
	Complained int64 `json:"complained"`
}

type usageDayOut struct {
	Date     string           `json:"date"`
	Stream   string           `json:"stream"`
	Counters usageCountersOut `json:"counters"`
}

type usageOutput struct {
	From   string           `json:"from"`
	To     string           `json:"to"`
	Stream string           `json:"stream"`
	Days   []usageDayOut    `json:"days"`
	Totals usageCountersOut `json:"totals"`
}

func toUsageCountersOut(c *corev1.UsageCounters) usageCountersOut {
	return usageCountersOut{
		Messages: c.GetMessages(), Accepted: c.GetAccepted(), Rejected: c.GetRejected(), Suppressed: c.GetSuppressed(),
		SizeBytes: c.GetSizeBytes(), Sent: c.GetSent(), Delivered: c.GetDelivered(), Deferred: c.GetDeferred(),
		Bounced: c.GetBounced(), Complained: c.GetComplained(),
	}
}

func usageGet(client corev1connect.UsageServiceClient) Tool {
	return Tool{
		Name:  "usage.get",
		Title: "Get the organization's usage",
		Description: "Returns your organization's metered email usage per UTC day and stream: messages and " +
			"recipients accepted, recipients rejected or suppressed at intake, bytes, and delivery outcomes " +
			"(sent, delivered, deferred, bounced, complained), plus totals for the range. Use it to answer " +
			"questions about volume, quota consumption and delivery rates. Defaults to the last 30 days; at most " +
			"366 days per call. Figures lag real time by about a minute. Read-only.",
		Scope:        ScopeUsageRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("usage.get.input"),
		OutputSchema: mustSchema("usage.get.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct {
				From   string `json:"from"`
				To     string `json:"to"`
				Stream string `json:"stream"`
			}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			stream := streamFromString(in.Stream)
			resp, err := client.GetUsage(ctx, coreRequest(call, &corev1.GetUsageRequest{
				StartDate: in.From, EndDate: in.To, Stream: stream,
			}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			m := resp.Msg
			out := usageOutput{
				From: m.GetStartDate(), To: m.GetEndDate(), Stream: streamName(stream),
				Days: make([]usageDayOut, 0, len(m.GetDays())), Totals: toUsageCountersOut(m.GetTotals()),
			}
			for _, d := range m.GetDays() {
				out.Days = append(out.Days, usageDayOut{
					Date: d.GetDate(), Stream: streamName(d.GetStream()), Counters: toUsageCountersOut(d.GetCounters()),
				})
			}
			return out, nil
		},
	}
}

type accountPlanLimitsOut struct {
	DailySends           int64 `json:"daily_sends"`
	Mailboxes            int64 `json:"mailboxes"`
	StorageBytes         int64 `json:"storage_bytes"`
	MCPHourlyBudget      int64 `json:"mcp_hourly_budget"`
	MaxBodyRetentionDays int64 `json:"max_body_retention_days"`
}

type accountPlanOutput struct {
	Plan                string               `json:"plan"`
	Limits              accountPlanLimitsOut `json:"limits"`
	AcceptedToday       int64                `json:"accepted_today"`
	AcceptedMonthToDate int64                `json:"accepted_month_to_date"`
	MailboxesUsed       int64                `json:"mailboxes_used"`
}

func planGet(client corev1connect.UsageServiceClient) Tool {
	return Tool{
		Name:  "plan.get",
		Title: "Get the organization's plan and limits",
		Description: "Returns your organization's plan, the limits in force (recipients per day, mailboxes, mailbox " +
			"storage, recipients per hour for one MCP credential, body retention) and the use so far: recipients " +
			"accepted today and this month, and the number of mailboxes. A mailboxes or storage limit of 0 means " +
			"none is enforced. Use it before a large send to see what is left of the daily limit. Read-only.",
		Scope:        ScopeUsageRead,
		Risk:         RiskRead,
		InputSchema:  mustSchema("plan.get.input"),
		OutputSchema: mustSchema("plan.get.output"),
		Handler: func(ctx context.Context, call Call, input json.RawMessage) (any, error) {
			var in struct{}
			if err := decodeInput(input, &in); err != nil {
				return nil, err
			}
			resp, err := client.GetPlanLimits(ctx, coreRequest(call, &corev1.GetPlanLimitsRequest{}))
			if err != nil {
				return nil, err //nolint:wrapcheck // mapped to a reason by AsToolError
			}
			m := resp.Msg
			limits := m.GetLimits()
			return accountPlanOutput{
				Plan: m.GetPlan(),
				Limits: accountPlanLimitsOut{
					DailySends: limits.GetDailySends(), Mailboxes: limits.GetMailboxes(), StorageBytes: limits.GetStorageBytes(),
					MCPHourlyBudget: limits.GetMcpHourlyBudget(), MaxBodyRetentionDays: limits.GetMaxBodyRetentionDays(),
				},
				AcceptedToday: m.GetAcceptedToday(), AcceptedMonthToDate: m.GetAcceptedMonthToDate(),
				MailboxesUsed: m.GetMailboxesUsed(),
			}, nil
		},
	}
}
