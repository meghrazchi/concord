package report_test

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
)

var (
	begin = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	ip    = netip.MustParseAddr
)

func TestParseDMARCProviders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		file string
		want model.DMARCReport
	}{
		{"google-dmarc.xml.gz", model.DMARCReport{
			ReportID: "14250368120934217731", Reporter: "google.com",
			Begin: begin, End: begin.Add(24*time.Hour - time.Second), Domain: "acme.example", Policy: "none",
			Records: []model.DMARCRecord{
				{SourceIP: ip("192.0.2.10"), Count: 1200, Disposition: "none", DKIMAligned: true, SPFAligned: true, HeaderFrom: "acme.example"},
				{SourceIP: ip("192.0.2.11"), Count: 300, Disposition: "none", DKIMAligned: true, HeaderFrom: "news.acme.example"},
				{SourceIP: ip("203.0.113.66"), Count: 7, Disposition: "none", HeaderFrom: "acme.example"},
			},
		}},
		{"microsoft-dmarc.xml", model.DMARCReport{
			ReportID: "4c7f1a2e9b6d4e0f8a3c5b7d9e1f2a3b", Reporter: "Enterprise Outlook",
			Begin: begin, End: begin.Add(24 * time.Hour), Domain: "acme.example", Policy: "quarantine",
			Records: []model.DMARCRecord{
				{SourceIP: ip("2001:db8::25"), Count: 42, Disposition: "none", DKIMAligned: true, SPFAligned: true, HeaderFrom: "acme.example"},
				{SourceIP: ip("198.51.100.7"), Count: 5, Disposition: "quarantine", HeaderFrom: "acme.example"},
			},
		}},
		{"yahoo-dmarc.zip", model.DMARCReport{
			ReportID: "1796601600.271828", Reporter: "Yahoo",
			Begin: begin, End: begin.Add(24*time.Hour - time.Second), Domain: "acme.example", Policy: "reject",
			Records: []model.DMARCRecord{
				{SourceIP: ip("192.0.2.10"), Count: 80, Disposition: "none", DKIMAligned: true, SPFAligned: true, HeaderFrom: "acme.example"},
				{SourceIP: ip("203.0.113.9"), Count: 3, Disposition: "reject", HeaderFrom: "acme.example"},
			},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			t.Parallel()
			doc, err := report.Decode(fixture(t, tt.file))
			require.NoError(t, err)
			got, err := report.ParseDMARC(doc, now)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// dmarcDoc renders a minimal report; fields replace parts of it.
type dmarcDoc struct {
	prolog, orgName, reportID, begin, end, domain, policy, records, extra string
}

func (d dmarcDoc) String() string {
	orDefault := func(v, def string) string {
		if v == "" {
			return def
		}
		if v == "-" {
			return ""
		}
		return v
	}
	return orDefault(d.prolog, `<?xml version="1.0" encoding="UTF-8"?>`) + "\n<feedback>" +
		"<report_metadata><org_name>" + orDefault(d.orgName, "google.com") + "</org_name>" +
		"<report_id>" + orDefault(d.reportID, "r-1") + "</report_id><date_range><begin>" +
		orDefault(d.begin, "1796515200") + "</begin><end>" + orDefault(d.end, "1796601599") + "</end></date_range></report_metadata>" +
		"<policy_published><domain>" + orDefault(d.domain, "acme.example") + "</domain><p>" + orDefault(d.policy, "none") + "</p></policy_published>" +
		orDefault(d.records, record("192.0.2.1", "1", "none", "pass", "pass", "acme.example")) + d.extra + "</feedback>"
}

func record(srcIP, count, disp, dkim, spf, from string) string {
	return "<record><row><source_ip>" + srcIP + "</source_ip><count>" + count + "</count><policy_evaluated><disposition>" +
		disp + "</disposition><dkim>" + dkim + "</dkim><spf>" + spf + "</spf></policy_evaluated></row>" +
		"<identifiers><header_from>" + from + "</header_from></identifiers></record>"
}

func TestParseDMARCNormalizes(t *testing.T) {
	t.Parallel()
	doc := dmarcDoc{
		prolog:   "-",
		orgName:  "  Mail\u202e Provider\t \u200b ",
		reportID: "  &lt;id-1@reports.example&gt;  ",
		domain:   " ACME.Example. ",
		policy:   " Reject ",
		records:  record(" ::ffff:192.0.2.9 ", " 12 ", "QUARANTINE", "PASS", "Fail", "Mail.ACME.example."),
		extra:    "<extensions><x:ext xmlns:x='urn:x'>v</x:ext></extensions><!-- comment -->",
	}.String()
	got, err := report.ParseDMARC([]byte("\xef\xbb\xbf"+doc), now)
	require.NoError(t, err)
	assert.Equal(t, "Mail Provider", got.Reporter)
	assert.Equal(t, "<id-1@reports.example>", got.ReportID)
	assert.Equal(t, "acme.example", got.Domain)
	assert.Equal(t, "reject", got.Policy)
	assert.Equal(t, []model.DMARCRecord{{
		SourceIP: ip("192.0.2.9"), Count: 12, Disposition: "quarantine", DKIMAligned: true, HeaderFrom: "mail.acme.example",
	}}, got.Records)
}

func TestParseDMARCReporterCap(t *testing.T) {
	t.Parallel()
	got, err := report.ParseDMARC([]byte(dmarcDoc{orgName: strings.Repeat("é", 300)}.String()), now)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat("é", model.MaxReporterLength), got.Reporter)
}

func TestParseDMARCASCIICharset(t *testing.T) {
	t.Parallel()
	_, err := report.ParseDMARC([]byte(dmarcDoc{prolog: `<?xml version="1.0" encoding="US-ASCII"?>`}.String()), now)
	require.NoError(t, err)
}

func TestParseDMARCNoRecords(t *testing.T) {
	t.Parallel()
	got, err := report.ParseDMARC([]byte(dmarcDoc{records: "-"}.String()), now)
	require.NoError(t, err)
	assert.Empty(t, got.Records)
}

func TestParseDMARCRefuses(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat("<a>", 10000) + strings.Repeat("</a>", 10000)
	tooMany := strings.Repeat("<a/>", report.MaxXMLElements+1)
	manyRecords := strings.Repeat(record("192.0.2.1", "1", "none", "pass", "pass", "acme.example"), report.MaxRecords+1)
	var attrs strings.Builder
	for i := range report.MaxXMLAttributes + 1 {
		fmt.Fprintf(&attrs, ` a%d="v"`, i)
	}
	tests := []struct {
		name string
		doc  string
	}{
		{"billion laughs", `<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lol"><!ENTITY lol2 "&lol;&lol;&lol;">]>` +
			dmarcDoc{prolog: "-", orgName: "&lol2;"}.String()},
		{"external entity", `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY xxe SYSTEM "file:///etc/passwd">]>` +
			dmarcDoc{prolog: "-", orgName: "&xxe;"}.String()},
		{"doctype only", `<!DOCTYPE feedback>` + dmarcDoc{prolog: "-"}.String()},
		{"undeclared entity", dmarcDoc{orgName: "&xxe;"}.String()},
		{"processing instruction", dmarcDoc{extra: `<?php echo 1 ?>`}.String()},
		{"stylesheet pi", `<?xml-stylesheet href="x"?>` + dmarcDoc{prolog: "-"}.String()},
		{"late xml decl", dmarcDoc{prolog: `<!-- c --><?xml version="1.0"?>`}.String()},
		{"other charset", dmarcDoc{prolog: `<?xml version="1.0" encoding="ISO-8859-1"?>`}.String()},
		{"deep nesting", dmarcDoc{extra: deep}.String()},
		{"too many elements", dmarcDoc{extra: "<x>" + tooMany + "</x>"}.String()},
		{"too many records", dmarcDoc{records: manyRecords}.String()},
		{"too many attributes", dmarcDoc{extra: "<x" + attrs.String() + "/>"}.String()},
		{"long attribute", dmarcDoc{extra: `<x a="` + strings.Repeat("v", report.MaxXMLText+1) + `"/>`}.String()},
		{"long text", dmarcDoc{extra: "<x>" + strings.Repeat("v", report.MaxXMLText+1) + "</x>"}.String()},
		{"two roots", dmarcDoc{}.String() + "<feedback/>"},
		{"wrong root", "<report/>"},
		{"no root", "<!-- nothing -->"},
		{"text outside root", dmarcDoc{}.String() + "junk"},
		{"not xml", "<feedback><unclosed></feedback>"},
		{"invalid utf8", dmarcDoc{orgName: "\xff\xfe"}.String()},
		{"bad structure", "<feedback><report_metadata><org_name><b>x</b></org_name></report_metadata></feedback>"},
		{"missing org_name", dmarcDoc{orgName: "-"}.String()},
		{"control-only org_name", dmarcDoc{orgName: "\u200b\u202e"}.String()},
		{"missing report_id", dmarcDoc{reportID: "-"}.String()},
		{"non-ascii report_id", dmarcDoc{reportID: "rapport-é"}.String()},
		{"long report_id", dmarcDoc{reportID: strings.Repeat("r", model.MaxReportIDLength+1)}.String()},
		{"bad begin", dmarcDoc{begin: "yesterday"}.String()},
		{"negative begin", dmarcDoc{begin: "-5"}.String()},
		{"huge end", dmarcDoc{end: "99999999999999"}.String()},
		{"reversed period", dmarcDoc{begin: "1796601599", end: "1796515200"}.String()},
		{"empty period", dmarcDoc{begin: "1796515200", end: "1796515200"}.String()},
		{"long period", dmarcDoc{begin: "1793000000", end: "1796601599"}.String()},
		{"future period", dmarcDoc{begin: "1796900000", end: "1796986400"}.String()},
		{"too old", dmarcDoc{begin: "1700000000", end: "1700086400"}.String()},
		{"missing domain", dmarcDoc{domain: "-"}.String()},
		{"single-label domain", dmarcDoc{domain: "localhost"}.String()},
		{"bad domain chars", dmarcDoc{domain: "ac_me.example"}.String()},
		{"unicode domain", dmarcDoc{domain: "ac\u212Ae.example"}.String()},
		{"hyphen label", dmarcDoc{domain: "-acme.example"}.String()},
		{"empty label", dmarcDoc{domain: "acme..example"}.String()},
		{"long label", dmarcDoc{domain: strings.Repeat("a", 64) + ".example"}.String()},
		{"long domain", dmarcDoc{domain: strings.Repeat("a.", 127) + "example"}.String()},
		{"dot domain", dmarcDoc{domain: "."}.String()},
		{"bad policy", dmarcDoc{policy: "monitor"}.String()},
		{"bad ip", dmarcDoc{records: record("192.0.2.300", "1", "none", "pass", "pass", "acme.example")}.String()},
		{"zoned ip", dmarcDoc{records: record("fe80::1%eth0", "1", "none", "pass", "pass", "acme.example")}.String()},
		{"zero count", dmarcDoc{records: record("192.0.2.1", "0", "none", "pass", "pass", "acme.example")}.String()},
		{"negative count", dmarcDoc{records: record("192.0.2.1", "-3", "none", "pass", "pass", "acme.example")}.String()},
		{"huge count", dmarcDoc{records: record("192.0.2.1", "1000000001", "none", "pass", "pass", "acme.example")}.String()},
		{"overflowing count", dmarcDoc{records: record("192.0.2.1", "99999999999999999999", "none", "pass", "pass", "acme.example")}.String()},
		{"bad disposition", dmarcDoc{records: record("192.0.2.1", "1", "pass", "pass", "pass", "acme.example")}.String()},
		{"bad dkim", dmarcDoc{records: record("192.0.2.1", "1", "none", "softfail", "pass", "acme.example")}.String()},
		{"bad spf", dmarcDoc{records: record("192.0.2.1", "1", "none", "pass", "", "acme.example")}.String()},
		{"bad header_from", dmarcDoc{records: record("192.0.2.1", "1", "none", "pass", "pass", "")}.String()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := report.ParseDMARC([]byte(tt.doc), now)
			require.ErrorIs(t, err, model.ErrInvalid)
			assert.Equal(t, model.DMARCReport{}, got)
			assert.NotContains(t, err.Error(), "passwd")
		})
	}
}

func TestParseDMARCOversize(t *testing.T) {
	t.Parallel()
	_, err := report.ParseDMARC(make([]byte, report.MaxDecodedBytes+1), now)
	require.ErrorIs(t, err, model.ErrInvalid)
}
