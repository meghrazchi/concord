package report_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestAggregateDMARC(t *testing.T) {
	t.Parallel()
	dmarcReport := model.DMARCReport{
		Begin: begin.Add(13 * time.Hour), End: begin.Add(37 * time.Hour), Domain: "acme.example",
		Records: []model.DMARCRecord{
			{SourceIP: ip("192.0.2.10"), Count: 100, Disposition: "none", DKIMAligned: true, SPFAligned: true, HeaderFrom: "acme.example"},
			{SourceIP: ip("192.0.2.10"), Count: 20, Disposition: "none", DKIMAligned: true, HeaderFrom: "news.acme.example"},
			{SourceIP: ip("192.0.2.10"), Count: 5, Disposition: "quarantine", SPFAligned: true, HeaderFrom: "acme.example"},
			{SourceIP: ip("203.0.113.66"), Count: 7, Disposition: "reject", HeaderFrom: "acme.example"},
			{SourceIP: ip("203.0.113.67"), Count: 7, Disposition: "quarantine", HeaderFrom: "acme.example"},
			// Not the report's domain: never counted.
			{SourceIP: ip("198.51.100.1"), Count: 1000, Disposition: "none", DKIMAligned: true, HeaderFrom: "other.example"},
			{SourceIP: ip("198.51.100.2"), Count: 1000, Disposition: "none", DKIMAligned: true, HeaderFrom: "notacme.example"},
		},
	}
	got := report.AggregateDMARC(dmarcReport)
	assert.Equal(t, []model.DMARCRow{
		{Day: begin, SourceIP: ip("192.0.2.10"), Messages: 125, DKIMPass: 120, SPFPass: 105, DMARCPass: 125, None: 120, Quarantine: 5},
		{Day: begin, SourceIP: ip("203.0.113.66"), Messages: 7, Reject: 7},
		{Day: begin, SourceIP: ip("203.0.113.67"), Messages: 7, Quarantine: 7},
	}, got)
	for _, row := range got {
		assert.Equal(t, row.Messages, row.None+row.Quarantine+row.Reject)
		assert.Equal(t, row.Messages-row.DMARCPass, row.Failed())
	}
	assert.Empty(t, report.AggregateDMARC(model.DMARCReport{Domain: "acme.example"}))
}

func TestAggregateDMARCKeepsTopRows(t *testing.T) {
	t.Parallel()
	r := model.DMARCReport{Begin: begin, Domain: "acme.example"}
	base := netip.MustParseAddr("2001:db8::")
	addr := base
	for i := range model.MaxReportRows + 5 {
		addr = addr.Next()
		r.Records = append(r.Records, model.DMARCRecord{
			SourceIP: addr, Count: int64(i + 1), Disposition: "none", HeaderFrom: "acme.example",
		})
	}
	got := report.AggregateDMARC(r)
	require.Len(t, got, model.MaxReportRows)
	assert.Equal(t, int64(model.MaxReportRows+5), got[0].Messages)
	assert.Equal(t, int64(6), got[len(got)-1].Messages)
}

func TestAggregateTLS(t *testing.T) {
	t.Parallel()
	tlsReport := model.TLSReport{
		Begin: begin.Add(5 * time.Hour),
		Policies: []model.TLSPolicyResult{
			{Type: "sts", Domain: "acme.example", Successful: 100, Failed: 6, Failures: []model.TLSFailure{
				{ResultType: "certificate-expired", Sessions: 2}, {ResultType: model.TLSResultOther, Sessions: 1},
			}},
			{Type: "sts", Domain: "acme.example", Successful: 50, Failed: 1, Failures: []model.TLSFailure{
				{ResultType: "certificate-expired", Sessions: 1},
			}},
			{Type: "no-policy-found", Domain: "acme.example", Successful: 0, Failed: 0},
			{Type: "tlsa", Domain: "acme.example", Successful: 0, Failed: 2, Failures: []model.TLSFailure{
				{ResultType: "dane-required", Sessions: 0},
			}},
			{Type: "sts", Domain: "mail.acme.example", Successful: 1000, Failed: 1000},
		},
	}
	got := report.AggregateTLS(tlsReport, "acme.example")
	assert.Equal(t, []model.TLSRow{
		{Day: begin, PolicyType: "sts", ResultType: "certificate-expired", Sessions: 3},
		{Day: begin, PolicyType: "sts", ResultType: model.TLSResultOther, Sessions: 4},
		{Day: begin, PolicyType: "sts", ResultType: model.TLSResultSuccess, Sessions: 150},
		{Day: begin, PolicyType: "tlsa", ResultType: model.TLSResultOther, Sessions: 2},
	}, got)
	assert.Empty(t, report.AggregateTLS(tlsReport, "other.example"))
}

func TestAggregateFixtures(t *testing.T) {
	t.Parallel()
	doc, err := report.Decode(fixture(t, "microsoft-tlsrpt.json"))
	require.NoError(t, err)
	tr, err := report.ParseTLSRPT(doc, now)
	require.NoError(t, err)
	assert.Equal(t, []model.TLSRow{
		{Day: begin, PolicyType: "sts", ResultType: "certificate-host-mismatch", Sessions: 3},
		{Day: begin, PolicyType: "sts", ResultType: model.TLSResultOther, Sessions: 1},
		{Day: begin, PolicyType: "sts", ResultType: model.TLSResultSuccess, Sessions: 210},
	}, report.AggregateTLS(tr, "acme.example"))

	doc, err = report.Decode(fixture(t, "google-dmarc.xml.gz"))
	require.NoError(t, err)
	dr, err := report.ParseDMARC(doc, now)
	require.NoError(t, err)
	rows := report.AggregateDMARC(dr)
	require.Len(t, rows, 3)
	var total model.DMARCRow
	for _, row := range rows {
		total.Add(row)
	}
	assert.Equal(t, model.DMARCRow{Messages: 1507, DKIMPass: 1500, SPFPass: 1200, DMARCPass: 1500, None: 1507}, total)
	assert.Equal(t, int64(7), total.Failed())
}
