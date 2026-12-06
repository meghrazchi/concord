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
