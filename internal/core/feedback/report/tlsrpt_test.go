package report_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback/report"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestParseTLSRPTProviders(t *testing.T) {
	t.Parallel()
	end := begin.Add(24*time.Hour - time.Second)
	tests := []struct {
		file string
		want model.TLSReport
	}{
		{"google-tlsrpt.json.gz", model.TLSReport{
			ReportID: "2026-12-06T00:00:00Z_acme.example", Reporter: "Google Inc.", Begin: begin, End: end,
			Policies: []model.TLSPolicyResult{{
				Type: "sts", Domain: "acme.example", Successful: 1450, Failed: 3,
				Failures: []model.TLSFailure{{ResultType: "certificate-expired", Sessions: 2}},
			}},
		}},
		{"microsoft-tlsrpt.json", model.TLSReport{
			ReportID: "133781234567890123+acme.example", Reporter: "Microsoft Corporation", Begin: begin, End: end,
			Policies: []model.TLSPolicyResult{
				{
					Type: "sts", Domain: "acme.example", Successful: 210, Failed: 4,
					Failures: []model.TLSFailure{
						{ResultType: "certificate-host-mismatch", Sessions: 3},
						{ResultType: model.TLSResultOther, Sessions: 1},
					},
				},
				{Type: "no-policy-found", Domain: "other.example", Successful: 99},
			},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			t.Parallel()
			doc, err := report.Decode(fixture(t, tt.file))
			require.NoError(t, err)
			got, err := report.ParseTLSRPT(doc, now)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// tlsDoc returns a minimal valid report as a map that cases modify.
func tlsDoc() map[string]any {
	return map[string]any{
		"organization-name": "Google Inc.",
		"date-range":        map[string]any{"start-datetime": "2026-12-06T00:00:00Z", "end-datetime": "2026-12-06T23:59:59Z"},
		"report-id":         "r-1",
		"policies": []any{map[string]any{
			"policy":  map[string]any{"policy-type": "sts", "policy-domain": "acme.example"},
			"summary": map[string]any{"total-successful-session-count": 10, "total-failure-session-count": 0},
		}},
	}
}

func policy0(d map[string]any) map[string]any {
	return d["policies"].([]any)[0].(map[string]any)
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func TestParseTLSRPTSumsFailures(t *testing.T) {
	t.Parallel()
	d := tlsDoc()
	p := policy0(d)
	p["policy"] = map[string]any{"policy-type": " TLSA ", "policy-domain": "ACME.example."}
	p["summary"] = map[string]any{"total-successful-session-count": 0, "total-failure-session-count": 2}
	p["failure-details"] = []any{
		map[string]any{"result-type": "dnssec-invalid", "failed-session-count": 2},
		map[string]any{"result-type": "DNSSEC-invalid", "failed-session-count": 3},
		map[string]any{"result-type": "made-up", "failed-session-count": 1},
	}
	got, err := report.ParseTLSRPT(append([]byte("\xef\xbb\xbf"), encode(t, d)...), now)
	require.NoError(t, err)
	require.Len(t, got.Policies, 1)
	assert.Equal(t, model.TLSPolicyResult{
		Type: "tlsa", Domain: "acme.example", Failed: 6,
		Failures: []model.TLSFailure{{ResultType: "dnssec-invalid", Sessions: 5}, {ResultType: model.TLSResultOther, Sessions: 1}},
	}, got.Policies[0])
}

func TestParseTLSRPTRefuses(t *testing.T) {
	t.Parallel()
	set := func(mut func(d map[string]any)) string {
		d := tlsDoc()
		mut(d)
		b, err := json.Marshal(d)
		if err != nil {
			panic(err)
		}
		return string(b)
	}
	setPolicy := func(mut func(p map[string]any)) string {
		return set(func(d map[string]any) { mut(policy0(d)) })
	}
	manyPolicies := set(func(d map[string]any) {
		ps := make([]any, report.MaxTLSPolicies+1)
		for i := range ps {
			ps[i] = policy0(tlsDoc())
		}
		d["policies"] = ps
	})
	manyDetails := setPolicy(func(p map[string]any) {
		ds := make([]any, report.MaxTLSFailureDetails+1)
		for i := range ds {
			ds[i] = map[string]any{"result-type": "validation-failure", "failed-session-count": 1}
		}
		p["failure-details"] = ds
	})
	tests := []struct {
		name string
		doc  string
	}{
		{"not json", "{"},
		{"array", "[]"},
		{"string", `"x"`},
		{"trailing data", set(func(map[string]any) {}) + "{}"},
		{"deep nesting", `{"x":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + "}"},
		{"too many tokens", `{"x":[` + strings.Repeat("0,", report.MaxJSONTokens) + "0]}"},
		{"wrong type", set(func(d map[string]any) { d["organization-name"] = 5 })},
		{"missing org", set(func(d map[string]any) { delete(d, "organization-name") })},
		{"missing id", set(func(d map[string]any) { delete(d, "report-id") })},
		{"control id", set(func(d map[string]any) { d["report-id"] = "a\nb" })},
		{"missing range", set(func(d map[string]any) { delete(d, "date-range") })},
		{"bad start", set(func(d map[string]any) {
			d["date-range"] = map[string]any{"start-datetime": "06/12/2026", "end-datetime": "2026-12-06T23:59:59Z"}
		})},
		{"bad end", set(func(d map[string]any) {
			d["date-range"] = map[string]any{"start-datetime": "2026-12-06T00:00:00Z", "end-datetime": "soon"}
		})},
		{"future", set(func(d map[string]any) {
			d["date-range"] = map[string]any{"start-datetime": "2027-01-06T00:00:00Z", "end-datetime": "2027-01-07T00:00:00Z"}
		})},
		{"no policies", set(func(d map[string]any) { d["policies"] = []any{} })},
		{"too many policies", manyPolicies},
		{"too many details", manyDetails},
		{"bad policy type", setPolicy(func(p map[string]any) {
			p["policy"] = map[string]any{"policy-type": "dane", "policy-domain": "acme.example"}
		})},
		{"bad policy domain", setPolicy(func(p map[string]any) {
			p["policy"] = map[string]any{"policy-type": "sts", "policy-domain": "acme"}
		})},
		{"missing summary", setPolicy(func(p map[string]any) { delete(p, "summary") })},
		{"negative count", setPolicy(func(p map[string]any) {
			p["summary"] = map[string]any{"total-successful-session-count": -1, "total-failure-session-count": 0}
		})},
		{"float count", setPolicy(func(p map[string]any) {
			p["summary"] = map[string]any{"total-successful-session-count": 1.5, "total-failure-session-count": 0}
		})},
		{"huge failure count", setPolicy(func(p map[string]any) {
			p["summary"] = map[string]any{"total-successful-session-count": 0, "total-failure-session-count": 1e13}
		})},
		{"huge number", `{"organization-name":"x","x":1` + strings.Repeat("0", 400) + `}`},
		{"bad detail count", setPolicy(func(p map[string]any) {
			p["failure-details"] = []any{map[string]any{"result-type": "validation-failure", "failed-session-count": -2}}
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := report.ParseTLSRPT([]byte(tt.doc), now)
			require.ErrorIs(t, err, model.ErrInvalid)
			assert.Equal(t, model.TLSReport{}, got)
		})
	}
}

func TestParseTLSRPTOversize(t *testing.T) {
	t.Parallel()
	_, err := report.ParseTLSRPT(make([]byte, report.MaxDecodedBytes+1), now)
	require.ErrorIs(t, err, model.ErrInvalid)
}
