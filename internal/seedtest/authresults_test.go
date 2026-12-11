package seedtest_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/seedtest"
)

// Authentication-Results headers in the formats the big providers write
// (addresses and IPs replaced by documentation values).
const (
	gmailHeader = `mx.google.com;
       dkim=pass header.i=@mail.concord.example header.s=s1 header.b=AbCdEf12;
       spf=pass (google.com: domain of bounce+x@bounces.concord.example designates 192.0.2.10 as permitted sender) smtp.mailfrom=bounce+x@bounces.concord.example;
       dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=concord.example`

	// Microsoft writes no authserv-id and puts the results in the first line.
	outlookHeader = `spf=pass (sender IP is 192.0.2.10)
 smtp.mailfrom=bounces.concord.example; dkim=pass (signature was verified)
 header.d=mail.concord.example;dmarc=pass action=none
 header.from=concord.example;compauth=pass reason=100`

	yahooHeader = `atlas-production.v2-mail-prod1-gq1.yahoo.com;
 dkim=pass header.i=@mail.concord.example header.s=s1;
 spf=pass smtp.mailfrom=bounces.concord.example;
 dmarc=pass(p=reject dis=none) header.from=concord.example`

	arcHeader = `i=1; mx.example.net; arc=pass smtp.remote-ip=192.0.2.10;
 dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass header.from=concord.example`
)

func TestSummarizeAuthentication(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		headers    []string
		fromDomain string
		authserv   string
		want       seedtest.AuthSummary
		passed     bool
	}{
		{
			name: "gmail", headers: []string{gmailHeader}, fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "mail.concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name: "outlook without an authserv-id", headers: []string{outlookHeader}, fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "mail.concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name: "yahoo", headers: []string{yahooHeader}, fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "mail.concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name: "arc result and a version tag", headers: []string{arcHeader}, fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "pass",
				DKIMDomain: "concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name:       "dkim passes for another domain: not aligned",
			headers:    []string{"mx.example.net; dkim=pass header.d=esp.example; spf=pass smtp.mailfrom=esp.example; dmarc=pass header.from=concord.example"},
			fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "esp.example", DKIMAligned: false, SPFAligned: false,
			},
		},
		{
			name:       "two signatures: the aligned one is reported",
			headers:    []string{"mx.example.net; dkim=pass header.d=esp.example; dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass"},
			fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name:       "failed dkim and softfail spf",
			headers:    []string{"mx.example.net; dkim=fail (bad signature) header.d=concord.example; spf=softfail smtp.mailfrom=concord.example; dmarc=fail (p=none) header.from=concord.example"},
			fromDomain: "concord.example",
			want:       seedtest.AuthSummary{SPF: "softfail", DKIM: "fail", DMARC: "fail", ARC: "missing", SPFAligned: true},
		},
		{
			name:       "no authentication results at all",
			headers:    nil,
			fromDomain: "concord.example",
			want:       seedtest.AuthSummary{SPF: "missing", DKIM: "missing", DMARC: "missing", ARC: "missing"},
		},
		{
			name:       "a header of an earlier hop is ignored when the authserv-id is set",
			headers:    []string{"mx.internal.example; dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass", "mx.google.com; dkim=fail header.d=concord.example; spf=fail; dmarc=fail"},
			fromDomain: "concord.example", authserv: "MX.Google.com",
			want: seedtest.AuthSummary{SPF: "fail", DKIM: "fail", DMARC: "fail", ARC: "missing"},
		},
		{
			name:       "the first header with a dmarc result wins",
			headers:    []string{"mx.a.example; arc=none", "mx.b.example; dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass"},
			fromDomain: "concord.example",
			want: seedtest.AuthSummary{
				SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "missing",
				DKIMDomain: "concord.example", DKIMAligned: true, SPFAligned: true,
			},
			passed: true,
		},
		{
			name:       "no header matches the authserv-id",
			headers:    []string{gmailHeader},
			fromDomain: "concord.example", authserv: "mx.other.example",
			want: seedtest.AuthSummary{SPF: "missing", DKIM: "missing", DMARC: "missing", ARC: "missing"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := seedtest.SummarizeAuthentication(tc.headers, tc.fromDomain, tc.authserv)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.passed, got.Passed())
		})
	}
}

func TestParseAuthenticationResultsShapes(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		value      string
		authserv   string
		wantMethod []string
	}{
		{"empty", "", "", nil},
		{"none result", "mx.example.net; none", "mx.example.net", nil},
		{"comment with a semicolon is not a separator", "mx.example.net; spf=pass (a; b) smtp.mailfrom=x.example", "mx.example.net", []string{"spf"}},
		{"nested comment", "mx.example.net; spf=pass (a (b) c) smtp.mailfrom=x.example", "mx.example.net", []string{"spf"}},
		{"quoted value with a semicolon", `mx.example.net; dkim=pass header.d="a;b.example"; spf=pass`, "mx.example.net", []string{"dkim", "spf"}},
		{"unterminated comment", "mx.example.net; spf=pass (never closed", "mx.example.net", []string{"spf"}},
		{"unterminated quote", `mx.example.net; spf=pass reason="never closed`, "mx.example.net", []string{"spf"}},
		{"upper case is folded", "MX.Example.NET; SPF=PASS", "mx.example.net", []string{"spf"}},
		{"entry without a result is skipped", "mx.example.net; spf=; dkim=pass", "mx.example.net", []string{"dkim"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parsed := seedtest.ParseAuthenticationResults(tc.value)
			assert.Equal(t, tc.authserv, parsed.AuthservID)
			var methods []string
			for _, entry := range parsed.Results {
				methods = append(methods, entry.Method)
			}
			assert.Equal(t, tc.wantMethod, methods)
		})
	}
}

func TestParseAuthenticationResultsKeepsProperties(t *testing.T) {
	t.Parallel()
	parsed := seedtest.ParseAuthenticationResults(`mx.example.net; dkim=pass header.d="Concord.Example" header.s=s1`)
	require.Len(t, parsed.Results, 1)
	assert.Equal(t, "Concord.Example", parsed.Results[0].Properties["header.d"])
	assert.Equal(t, "s1", parsed.Results[0].Properties["header.s"])
}

func TestAlignmentIsRelaxed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		from, signer string
		aligned      bool
	}{
		{"concord.example", "concord.example", true},
		{"concord.example", "mail.concord.example", true},
		{"mail.concord.example", "concord.example", true},
		{"concord.example", "evil-concord.example", false},
		{"concord.example", "concord.example.evil.test", false},
		{"a.co.uk", "b.co.uk", false}, // public suffix: different organizations
		{"concord.example", "", false},
	}
	for _, tc := range cases {
		header := "mx.example.net; dkim=pass header.d=" + tc.signer + "; spf=pass; dmarc=pass"
		got := seedtest.SummarizeAuthentication([]string{header}, tc.from, "")
		assert.Equal(t, tc.aligned, got.DKIMAligned, "%s signed by %s", tc.from, tc.signer)
	}
}

func TestOversizedHeaderIsCut(t *testing.T) {
	t.Parallel()
	value := "mx.example.net; spf=pass; " + strings.Repeat("x=y; ", 100_000)
	parsed := seedtest.ParseAuthenticationResults(value)
	assert.Less(t, len(parsed.Results), 4_000, "only the first 16 KiB are read")
	assert.Equal(t, "spf", parsed.Results[0].Method)
}

func FuzzParseAuthenticationResults(f *testing.F) {
	for _, seed := range []string{gmailHeader, outlookHeader, yahooHeader, arcHeader, "", ";", `"`, "(", "a=b;c=d;;", `x; y="z`, "(((((", `\`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		parsed := seedtest.ParseAuthenticationResults(value)
		for _, entry := range parsed.Results {
			if entry.Method == "" || entry.Result == "" {
				t.Fatalf("empty method or result in %q", value)
			}
		}
		// The summary never panics and is internally consistent.
		summary := seedtest.SummarizeAuthentication([]string{value}, "concord.example", "")
		if summary.Passed() && (summary.SPF != "pass" || summary.DKIM != "pass" || summary.DMARC != "pass" || !summary.DKIMAligned) {
			t.Fatalf("Passed without the pass results: %+v", summary)
		}
	})
}
