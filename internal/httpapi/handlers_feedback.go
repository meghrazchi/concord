package httpapi

import (
	"net/http"
	"strconv"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
)

type dmarcCountsJSON struct {
	Messages              int64 `json:"messages"`
	DKIMPass              int64 `json:"dkim_pass"`
	SPFPass               int64 `json:"spf_pass"`
	DMARCPass             int64 `json:"dmarc_pass"`
	DMARCFail             int64 `json:"dmarc_fail"`
	DispositionNone       int64 `json:"disposition_none"`
	DispositionQuarantine int64 `json:"disposition_quarantine"`
	DispositionReject     int64 `json:"disposition_reject"`
}

type dmarcSourceJSON struct {
	SourceIP   string `json:"source_ip"`
	PlatformIP bool   `json:"platform_ip"`
	dmarcCountsJSON
}

type dmarcDayJSON struct {
	Date    string            `json:"date"`
	Total   dmarcCountsJSON   `json:"total"`
	Sources []dmarcSourceJSON `json:"sources"`
}

type dmarcSummaryJSON struct {
	DomainID   string          `json:"domain_id"`
	DomainName string          `json:"domain_name"`
	Days       int32           `json:"days"`
	Reports    int64           `json:"reports"`
	Reporters  []string        `json:"reporters"`
	Total      dmarcCountsJSON `json:"total"`
	Data       []dmarcDayJSON  `json:"data"`
}

type tlsResultJSON struct {
	PolicyType string `json:"policy_type"`
	ResultType string `json:"result_type"`
	Sessions   int64  `json:"sessions"`
}

type tlsDayJSON struct {
	Date               string          `json:"date"`
	SuccessfulSessions int64           `json:"successful_sessions"`
	FailedSessions     int64           `json:"failed_sessions"`
	Results            []tlsResultJSON `json:"results"`
}

type tlsSummaryJSON struct {
	DomainID           string       `json:"domain_id"`
	DomainName         string       `json:"domain_name"`
	Days               int32        `json:"days"`
	Reports            int64        `json:"reports"`
	Reporters          []string     `json:"reporters"`
	SuccessfulSessions int64        `json:"successful_sessions"`
	FailedSessions     int64        `json:"failed_sessions"`
	Data               []tlsDayJSON `json:"data"`
}

func toDMARCCounts(c *corev1.DMARCCounts) dmarcCountsJSON {
	return dmarcCountsJSON{
		Messages: c.GetMessages(), DKIMPass: c.GetDkimPass(), SPFPass: c.GetSpfPass(), DMARCPass: c.GetDmarcPass(),
		DMARCFail: c.GetDmarcFail(), DispositionNone: c.GetDispositionNone(),
		DispositionQuarantine: c.GetDispositionQuarantine(), DispositionReject: c.GetDispositionReject(),
	}
}

// defaultSummaryDays is the period of a summary without ?days.
const defaultSummaryDays = 30

// daysQuery parses ?days (1 to 400, default 30).
func daysQuery(w http.ResponseWriter, r *http.Request) (int32, bool) {
	v := r.URL.Query().Get("days")
	if v == "" {
		return defaultSummaryDays, true
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 1 || n > 400 {
		invalid(w, r, "days", "days must be a whole number from 1 to 400.")
		return 0, false
	}
	return int32(n), true
}

func dayString(d *timestamppb.Timestamp) string { return d.AsTime().UTC().Format(time.DateOnly) }

// getDMARCSummary serves GET /v1/domains/{id}/dmarc (analytics:read): the
// domain's DMARC aggregate reports summed per day and source IP.
func (a *API) getDMARCSummary(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	days, ok := daysQuery(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	res, ok := call(a, w, r, &corev1.GetDMARCSummaryRequest{DomainId: id, Days: days}, a.feedback.GetDMARCSummary)
	if !ok {
		return
	}
	out := dmarcSummaryJSON{
		DomainID: id, DomainName: res.GetDomainName(), Days: days, Reports: res.GetReports(),
		Reporters: append([]string{}, res.GetReporters()...), Total: toDMARCCounts(res.GetTotal()),
		Data: make([]dmarcDayJSON, 0, len(res.GetDays())),
	}
	for _, d := range res.GetDays() {
		day := dmarcDayJSON{Date: dayString(d.GetDay()), Total: toDMARCCounts(d.GetTotal()), Sources: make([]dmarcSourceJSON, 0, len(d.GetSources()))}
		for _, s := range d.GetSources() {
			day.Sources = append(day.Sources, dmarcSourceJSON{SourceIP: s.GetSourceIp(), PlatformIP: s.GetPlatformIp(), dmarcCountsJSON: toDMARCCounts(s.GetCounts())})
		}
		out.Data = append(out.Data, day)
	}
	writeJSON(w, r, http.StatusOK, out)
}

// getTLSReportSummary serves GET /v1/domains/{id}/tls-reports
// (analytics:read): the domain's SMTP TLS reports summed per day, policy
// type and result type.
func (a *API) getTLSReportSummary(w http.ResponseWriter, r *http.Request) {
	if !authorize(w, r) {
		return
	}
	days, ok := daysQuery(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	res, ok := call(a, w, r, &corev1.GetTLSReportSummaryRequest{DomainId: id, Days: days}, a.feedback.GetTLSReportSummary)
	if !ok {
		return
	}
	out := tlsSummaryJSON{
		DomainID: id, DomainName: res.GetDomainName(), Days: days, Reports: res.GetReports(),
		Reporters: append([]string{}, res.GetReporters()...), SuccessfulSessions: res.GetSuccessfulSessions(),
		FailedSessions: res.GetFailedSessions(), Data: make([]tlsDayJSON, 0, len(res.GetDays())),
	}
	for _, d := range res.GetDays() {
		day := tlsDayJSON{
			Date: dayString(d.GetDay()), SuccessfulSessions: d.GetSuccessfulSessions(), FailedSessions: d.GetFailedSessions(),
			Results: make([]tlsResultJSON, 0, len(d.GetResults())),
		}
		for _, x := range d.GetResults() {
			day.Results = append(day.Results, tlsResultJSON{PolicyType: x.GetPolicyType(), ResultType: x.GetResultType(), Sessions: x.GetSessions()})
		}
		out.Data = append(out.Data, day)
	}
	writeJSON(w, r, http.StatusOK, out)
}
