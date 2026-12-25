package httpapi

import (
	"net/http"
	"regexp"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

// dateParamRE is the shape of a from/to parameter; the core checks that it
// is a real date and that the range is allowed.
var dateParamRE = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

type usageCountersJSON struct {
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

type usageDayJSON struct {
	Date   string `json:"date"`
	Stream string `json:"stream"`
	usageCountersJSON
}

type usageJSON struct {
	From   string            `json:"from"`
	To     string            `json:"to"`
	Stream string            `json:"stream"`
	Data   []usageDayJSON    `json:"data"`
	Totals usageCountersJSON `json:"totals"`
}

func toUsageCounters(c *corev1.UsageCounters) usageCountersJSON {
	return usageCountersJSON{
		Messages: c.GetMessages(), Accepted: c.GetAccepted(), Rejected: c.GetRejected(), Suppressed: c.GetSuppressed(),
		SizeBytes: c.GetSizeBytes(), Sent: c.GetSent(), Delivered: c.GetDelivered(), Deferred: c.GetDeferred(),
		Bounced: c.GetBounced(), Complained: c.GetComplained(),
	}
}

// getUsage serves GET /v1/usage?from=&to=&stream= (usage:read): the
// organization's metered usage per UTC day and stream. The range is
// bounded (at most 366 days), so the response is not paginated.
func (a *API) getUsage(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	q := r.URL.Query()
	fromDate, toDate := q.Get("from"), q.Get("to")
	if fromDate != "" && !dateParamRE.MatchString(fromDate) {
		invalid(w, r, "from", "from must be a date such as 2026-12-01.")
		return
	}
	if toDate != "" && !dateParamRE.MatchString(toDate) {
		invalid(w, r, "to", "to must be a date such as 2026-12-01.")
		return
	}
	stream, ok := streamQuery(w, r)
	if !ok {
		return
	}
	res, ok := call(a, w, r, &corev1.GetUsageRequest{StartDate: fromDate, EndDate: toDate, Stream: stream}, a.usage.GetUsage)
	if !ok {
		return
	}
	out := usageJSON{
		From: res.GetStartDate(), To: res.GetEndDate(), Stream: streamName(stream),
		Data: make([]usageDayJSON, 0, len(res.GetDays())), Totals: toUsageCounters(res.GetTotals()),
	}
	for _, d := range res.GetDays() {
		out.Data = append(out.Data, usageDayJSON{
			Date: d.GetDate(), Stream: streamName(d.GetStream()), usageCountersJSON: toUsageCounters(d.GetCounters()),
		})
	}
	writeJSON(w, r, http.StatusOK, out)
}

type planLimitsJSON struct {
	DailySends           int64 `json:"daily_sends"`
	Mailboxes            int64 `json:"mailboxes"`
	StorageBytes         int64 `json:"storage_bytes"`
	MCPHourlyBudget      int64 `json:"mcp_hourly_budget"`
	MaxBodyRetentionDays int64 `json:"max_body_retention_days"`
}

type planUsageJSON struct {
	AcceptedToday       int64 `json:"accepted_today"`
	AcceptedMonthToDate int64 `json:"accepted_month_to_date"`
	Mailboxes           int64 `json:"mailboxes"`
}

type planJSON struct {
	Plan   string         `json:"plan"`
	Limits planLimitsJSON `json:"limits"`
	Usage  planUsageJSON  `json:"usage"`
}

// getPlan serves GET /v1/plan (usage:read): the organization's plan, the
// limits in force and the use against them.
func (a *API) getPlan(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	res, ok := call(a, w, r, &corev1.GetPlanLimitsRequest{}, a.usage.GetPlanLimits)
	if !ok {
		return
	}
	limits := res.GetLimits()
	writeJSON(w, r, http.StatusOK, planJSON{
		Plan: res.GetPlan(),
		Limits: planLimitsJSON{
			DailySends: limits.GetDailySends(), Mailboxes: limits.GetMailboxes(), StorageBytes: limits.GetStorageBytes(),
			MCPHourlyBudget: limits.GetMcpHourlyBudget(), MaxBodyRetentionDays: limits.GetMaxBodyRetentionDays(),
		},
		Usage: planUsageJSON{
			AcceptedToday: res.GetAcceptedToday(), AcceptedMonthToDate: res.GetAcceptedMonthToDate(),
			Mailboxes: res.GetMailboxesUsed(),
		},
	})
}
