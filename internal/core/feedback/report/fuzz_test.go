package report_test

import (
	"archive/zip"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
)

// checkHeader asserts the invariants of a sanitized reporter name and
// report ID.
func checkHeader(t *testing.T, reporter, id string) {
	t.Helper()
	require.NotEmpty(t, reporter)
	require.True(t, utf8.ValidString(reporter))
	require.LessOrEqual(t, utf8.RuneCountInString(reporter), model.MaxReporterLength)
	for _, r := range reporter {
		require.False(t, unicode.IsControl(r) || unicode.Is(unicode.Cf, r), "reporter keeps a control or format character")
	}
	require.NotEmpty(t, id)
	require.LessOrEqual(t, len(id), model.MaxReportIDLength)
	for i := range len(id) {
		require.True(t, id[i] >= 0x20 && id[i] <= 0x7e, "report ID is not printable ASCII")
	}
}

func FuzzDecode(f *testing.F) {
	xml := fixture(f, "google-dmarc.xml")
	f.Add(xml)
	f.Add(fixture(f, "google-dmarc.xml.gz"))
	f.Add(fixture(f, "yahoo-dmarc.zip"))
	f.Add(fixture(f, "google-tlsrpt.json.gz"))
	f.Add(gz(f, gz(f, xml)))
	f.Add(zipOf(f, zipEntry{name: "a", body: xml, method: zip.Store}, zipEntry{name: "b", body: xml}))
	f.Add([]byte{0x1f, 0x8b})
	f.Add([]byte("PK\x03\x04"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		out, err := report.Decode(raw)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			require.Nil(t, out)
			return
		}
		require.LessOrEqual(t, len(out), report.MaxDecodedBytes)
		require.False(t, strings.HasPrefix(string(out), "\x1f\x8b") || strings.HasPrefix(string(out), "PK\x03\x04"),
			"decoded output is still compressed")
	})
}

func FuzzParseDMARC(f *testing.F) {
	for _, name := range []string{"google-dmarc.xml", "microsoft-dmarc.xml", "yahoo-dmarc.xml"} {
		f.Add(fixture(f, name))
	}
	f.Add([]byte(dmarcDoc{extra: "<!DOCTYPE x>"}.String()))
	f.Add([]byte(dmarcDoc{records: record("::ffff:192.0.2.1", "3", "reject", "fail", "pass", "sub.acme.example")}.String()))
	f.Fuzz(func(t *testing.T, data []byte) {
		parsed, err := report.ParseDMARC(data, now)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		checkHeader(t, parsed.Reporter, parsed.ReportID)
		require.True(t, parsed.Begin.Before(parsed.End))
		require.LessOrEqual(t, parsed.End.Sub(parsed.Begin), model.MaxReportSpan)
		require.LessOrEqual(t, len(parsed.Records), report.MaxRecords)
		require.Contains(t, []string{"none", "quarantine", "reject"}, parsed.Policy)
		var want int64
		for _, rec := range parsed.Records {
			require.GreaterOrEqual(t, rec.Count, int64(1))
			require.LessOrEqual(t, rec.Count, int64(report.MaxRecordCount))
			require.True(t, rec.SourceIP.IsValid())
			require.False(t, rec.SourceIP.Is4In6())
			require.Equal(t, strings.ToLower(rec.HeaderFrom), rec.HeaderFrom)
			if rec.HeaderFrom == parsed.Domain || strings.HasSuffix(rec.HeaderFrom, "."+parsed.Domain) {
				want += rec.Count
			}
		}
		var got int64
		for _, row := range report.AggregateDMARC(parsed) {
			require.Equal(t, row.Messages, row.None+row.Quarantine+row.Reject)
			require.LessOrEqual(t, row.DMARCPass, row.Messages)
			require.LessOrEqual(t, max(row.DKIMPass, row.SPFPass), row.DMARCPass)
			require.Equal(t, model.Day(parsed.Begin), row.Day)
			got += row.Messages
		}
		require.Equal(t, want, got)
	})
}

func FuzzParseTLSRPT(f *testing.F) {
	f.Add(fixture(f, "google-tlsrpt.json"))
	f.Add(fixture(f, "microsoft-tlsrpt.json"))
	f.Add([]byte(`{"x":[[[[[[[[[[[[[[[[[[]]]]]]]]]]]]]]]]]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		parsed, err := report.ParseTLSRPT(data, now)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		checkHeader(t, parsed.Reporter, parsed.ReportID)
		require.True(t, parsed.Begin.Before(parsed.End))
		require.NotEmpty(t, parsed.Policies)
		require.LessOrEqual(t, len(parsed.Policies), report.MaxTLSPolicies)
		domains := map[string]bool{}
		for _, p := range parsed.Policies {
			require.GreaterOrEqual(t, p.Successful, int64(0))
			var sum int64
			for _, fl := range p.Failures {
				require.GreaterOrEqual(t, fl.Sessions, int64(0))
				sum += fl.Sessions
			}
			require.LessOrEqual(t, sum, p.Failed)
			domains[p.Domain] = true
		}
		for d := range domains {
			var success, failed int64
			for _, p := range parsed.Policies {
				if p.Domain == d {
					success += p.Successful
					failed += p.Failed
				}
			}
			var gotS, gotF int64
			for _, row := range report.AggregateTLS(parsed, d) {
				require.Positive(t, row.Sessions)
				if row.ResultType == model.TLSResultSuccess {
					gotS += row.Sessions
				} else {
					gotF += row.Sessions
				}
			}
			require.Equal(t, success, gotS)
			require.Equal(t, failed, gotF)
		}
	})
}
