package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// JSON limits of a TLS report, checked by a token scan before decoding.
const (
	// MaxJSONDepth bounds nesting (a report needs 4 levels).
	MaxJSONDepth = 16
	// MaxJSONTokens bounds the tokens of a document.
	MaxJSONTokens = 1 << 20
	// MaxTLSPolicies bounds the policies of a report.
	MaxTLSPolicies = 1000
	// MaxTLSFailureDetails bounds the failure-details of a report (all
	// policies together).
	MaxTLSFailureDetails = 10000
	// MaxSessionCount bounds one session count.
	MaxSessionCount = 1_000_000_000_000
)

// tlsResultTypes are the result types of RFC 8460 §4.3.
var tlsResultTypes = []string{
	"starttls-not-supported", "certificate-host-mismatch", "certificate-expired",
	"certificate-not-trusted", "validation-failure", "tlsa-invalid", "dnssec-invalid",
	"dane-required", "sts-policy-fetch-error", "sts-policy-invalid", "sts-webpki-invalid",
}

// ParseTLSRPT parses an SMTP TLS report (RFC 8460 §4) received at now.
// Unknown members (contact-info, mx-host, sending-mta-ip, ...) are
// ignored; result types RFC 8460 does not define become
// model.TLSResultOther. A policy whose failure-details add up to more than
// its total-failure-session-count reports the larger sum as Failed. Errors
// match model.ErrInvalid.
func ParseTLSRPT(data []byte, now time.Time) (model.TLSReport, error) {
	if len(data) > MaxDecodedBytes {
		return model.TLSReport{}, model.Invalid("data", "decompresses to more than 32 MiB")
	}
	data = bytes.TrimPrefix(data, utf8BOM)
	if err := scanJSON(data); err != nil {
		return model.TLSReport{}, err
	}
	var doc jsonReport
	if err := json.Unmarshal(data, &doc); err != nil {
		return model.TLSReport{}, model.Invalid("report", "is not a valid TLS report")
	}
	return doc.validate(now)
}

// scanJSON checks that data is one JSON object within the depth and token
// limits, with nothing after it.
func scanJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	tok, err := decoder.Token()
	if err != nil || tok != json.Delim('{') {
		return model.Invalid("report", "must be a JSON object")
	}
	depth, tokens := 1, 1
	for depth > 0 {
		tok, err := decoder.Token()
		if err != nil {
			return model.Invalid("report", "is not valid JSON")
		}
		tokens++
		if tokens > MaxJSONTokens {
			return model.Invalid("report", "has too many values")
		}
		switch tok {
		case json.Delim('{'), json.Delim('['):
			depth++
			if depth > MaxJSONDepth {
				return model.Invalid("report", "is nested too deeply")
			}
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return model.Invalid("report", "has data after the JSON object")
	}
	return nil
}

type jsonReport struct {
	OrgName   string `json:"organization-name"`
	DateRange struct {
		Start string `json:"start-datetime"`
		End   string `json:"end-datetime"`
	} `json:"date-range"`
	ReportID string       `json:"report-id"`
	Policies []jsonPolicy `json:"policies"`
}

type jsonPolicy struct {
	Policy struct {
		Type   string `json:"policy-type"`
		Domain string `json:"policy-domain"`
	} `json:"policy"`
	Summary struct {
		Successful json.Number `json:"total-successful-session-count"`
		Failed     json.Number `json:"total-failure-session-count"`
	} `json:"summary"`
	Failures []struct {
		ResultType string      `json:"result-type"`
		Sessions   json.Number `json:"failed-session-count"`
	} `json:"failure-details"`
}

func (doc *jsonReport) validate(now time.Time) (model.TLSReport, error) {
	var (
		parsed model.TLSReport
		err    error
	)
	if parsed.Reporter, err = reporterName("organization-name", doc.OrgName); err != nil {
		return model.TLSReport{}, err
	}
	if parsed.ReportID, err = reportID("report-id", doc.ReportID); err != nil {
		return model.TLSReport{}, err
	}
	begin, err := rfc3339("date-range.start-datetime", doc.DateRange.Start)
	if err != nil {
		return model.TLSReport{}, err
	}
	end, err := rfc3339("date-range.end-datetime", doc.DateRange.End)
	if err != nil {
		return model.TLSReport{}, err
	}
	if parsed.Begin, parsed.End, err = period(begin, end, now); err != nil {
		return model.TLSReport{}, err
	}
	if len(doc.Policies) == 0 {
		return model.TLSReport{}, model.Invalid("policies", "is required")
	}
	if len(doc.Policies) > MaxTLSPolicies {
		return model.TLSReport{}, model.Invalid("policies", "too many policies")
	}
	details := 0
	parsed.Policies = make([]model.TLSPolicyResult, 0, len(doc.Policies))
	for i := range doc.Policies {
		p := &doc.Policies[i]
		if details += len(p.Failures); details > MaxTLSFailureDetails {
			return model.TLSReport{}, model.Invalid("failure-details", "too many failure details")
		}
		res, err := p.validate()
		if err != nil {
			return model.TLSReport{}, err
		}
		parsed.Policies = append(parsed.Policies, res)
	}
	return parsed, nil
}

func (p *jsonPolicy) validate() (model.TLSPolicyResult, error) {
	var (
		res model.TLSPolicyResult
		err error
	)
	switch t := strings.ToLower(strings.TrimSpace(p.Policy.Type)); t {
	case model.TLSPolicySTS, model.TLSPolicyTLSA, model.TLSPolicyNoPolicy:
		res.Type = t
	default:
		return model.TLSPolicyResult{}, model.Invalid("policy.policy-type", "must be sts, tlsa or no-policy-found")
	}
	if res.Domain, err = domainName("policy.policy-domain", p.Policy.Domain); err != nil {
		return model.TLSPolicyResult{}, err
	}
	if res.Successful, err = sessions("summary.total-successful-session-count", p.Summary.Successful); err != nil {
		return model.TLSPolicyResult{}, err
	}
	if res.Failed, err = sessions("summary.total-failure-session-count", p.Summary.Failed); err != nil {
		return model.TLSPolicyResult{}, err
	}
	byType := map[string]int64{}
	var sum int64
	for i := range p.Failures {
		f := &p.Failures[i]
		n, err := sessions("failure-details.failed-session-count", f.Sessions)
		if err != nil {
			return model.TLSPolicyResult{}, err
		}
		rt := strings.ToLower(strings.TrimSpace(f.ResultType))
		if !slices.Contains(tlsResultTypes, rt) {
			rt = model.TLSResultOther
		}
		// At most MaxTLSFailureDetails counts of at most MaxSessionCount
		// each: the sums cannot overflow.
		byType[rt] += n
		sum += n
	}
	res.Failed = max(res.Failed, sum)
	for _, rt := range append(slices.Clone(tlsResultTypes), model.TLSResultOther) {
		if n, ok := byType[rt]; ok {
			res.Failures = append(res.Failures, model.TLSFailure{ResultType: rt, Sessions: n})
		}
	}
	return res, nil
}

// rfc3339 parses a date-time of the report.
func rfc3339(field, s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(s))
	if err != nil {
		return time.Time{}, model.Invalid(field, "must be an RFC 3339 date-time")
	}
	return t.UTC(), nil
}

// sessions parses a session count: a whole number from 0 to
// MaxSessionCount.
func sessions(field string, n json.Number) (int64, error) {
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v < 0 || v > MaxSessionCount {
		return 0, model.Invalid(field, "must be a whole number from 0 to 1000000000000")
	}
	return v, nil
}
