package report

import (
	"cmp"
	"net/netip"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
)

// AggregateDMARC sums r's records per source IP into the rows that are
// stored: Day is the UTC day r begins, DMARCPass counts messages with
// aligned DKIM or SPF, and the dispositions are counted as applied. Only
// records whose header From is r.Domain or one of its subdomains count
// (a report lists only those, but the input is untrusted). Rows are
// ordered by Messages, most first, then by IP; when a report has more
// than model.MaxReportRows source IPs only the model.MaxReportRows that
// sent the most messages are kept.
func AggregateDMARC(r model.DMARCReport) []model.DMARCRow {
	day := model.Day(r.Begin)
	byIP := map[netip.Addr]*model.DMARCRow{}
	for i := range r.Records {
		rec := &r.Records[i]
		if !isWithin(rec.HeaderFrom, r.Domain) {
			continue
		}
		row, ok := byIP[rec.SourceIP]
		if !ok {
			row = &model.DMARCRow{Day: day, SourceIP: rec.SourceIP}
			byIP[rec.SourceIP] = row
		}
		row.Messages += rec.Count
		if rec.DKIMAligned {
			row.DKIMPass += rec.Count
		}
		if rec.SPFAligned {
			row.SPFPass += rec.Count
		}
		if rec.DKIMAligned || rec.SPFAligned {
			row.DMARCPass += rec.Count
		}
		switch rec.Disposition {
		case model.DispositionQuarantine:
			row.Quarantine += rec.Count
		case model.DispositionReject:
			row.Reject += rec.Count
		default:
			row.None += rec.Count
		}
	}
	out := make([]model.DMARCRow, 0, len(byIP))
	for _, row := range byIP {
		out = append(out, *row)
	}
	slices.SortFunc(out, func(a, b model.DMARCRow) int {
		if c := cmp.Compare(b.Messages, a.Messages); c != 0 {
			return c
		}
		return a.SourceIP.Compare(b.SourceIP)
	})
	if len(out) > model.MaxReportRows {
		out = out[:model.MaxReportRows]
	}
	return out
}

// AggregateTLS sums the policies of r about domain (exact match; both are
// normalized names) per policy type and result type: one
// model.TLSResultSuccess row per policy type with successful sessions, one
// row per failure result type, and the failed sessions the failure-details
// do not explain as model.TLSResultOther. Day is the UTC day tlsReport begins.
// Rows are ordered by policy type, then result type.
func AggregateTLS(tlsReport model.TLSReport, domain string) []model.TLSRow {
	type key struct{ policy, result string }
	sums := map[key]int64{}
	for i := range tlsReport.Policies {
		policy := &tlsReport.Policies[i]
		if policy.Domain != domain {
			continue
		}
		if policy.Successful > 0 {
			sums[key{policy.Type, model.TLSResultSuccess}] += policy.Successful
		}
		var explained int64
		for _, f := range policy.Failures {
			if f.Sessions > 0 {
				sums[key{policy.Type, f.ResultType}] += f.Sessions
			}
			explained += f.Sessions
		}
		if rest := policy.Failed - explained; rest > 0 {
			sums[key{policy.Type, model.TLSResultOther}] += rest
		}
	}
	day := model.Day(tlsReport.Begin)
	out := make([]model.TLSRow, 0, len(sums))
	for k, n := range sums {
		out = append(out, model.TLSRow{Day: day, PolicyType: k.policy, ResultType: k.result, Sessions: n})
	}
	slices.SortFunc(out, func(a, b model.TLSRow) int {
		if c := cmp.Compare(a.PolicyType, b.PolicyType); c != 0 {
			return c
		}
		return cmp.Compare(a.ResultType, b.ResultType)
	})
	// At most 3 policy types × 13 result types: far below MaxReportRows.
	return out
}
