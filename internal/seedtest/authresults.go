// Package seedtest is the seed-inbox placement test of "concordctl
// deliverability seed-test" (docs/DELIVERABILITY.md §7): it sends one tagged
// message per egress pool, finds it in the seed mailboxes over IMAP and
// records the folder it landed in, the authentication results the receiving
// provider wrote and the delivery latency.
//
// The package has no knowledge of the Mail Core: the sender and the
// mailboxes are ports (Sender, Mailbox) with SMTP and IMAP adapters.
package seedtest

import (
	"strings"

	"golang.org/x/net/publicsuffix"
)

// maxAuthResultsBytes bounds one Authentication-Results header that is parsed;
// a longer value is cut (receivers write a few hundred bytes).
const maxAuthResultsBytes = 16 << 10

// Result words of RFC 8601 that the placement test decides on.
const (
	ResultPass = "pass"
	// ResultMissing is reported for a method the header does not mention.
	ResultMissing = "missing"
)

// MethodResult is one "method=result property=value ..." entry of an
// Authentication-Results header.
type MethodResult struct {
	Method string
	Result string
	// Properties maps "ptype.property" (for example "header.d") to its value.
	Properties map[string]string
}

// ParsedAuthResults is one parsed Authentication-Results header.
type ParsedAuthResults struct {
	// AuthservID is the receiving server's identity; empty when the header
	// has none (Microsoft writes such headers).
	AuthservID string
	Results    []MethodResult
}

// ParseAuthenticationResults parses the value of an Authentication-Results
// header (RFC 8601). It never fails: whatever cannot be read is skipped, so
// a header of a provider that deviates from the RFC still yields the
// results that are readable.
func ParseAuthenticationResults(value string) ParsedAuthResults {
	if len(value) > maxAuthResultsBytes {
		value = value[:maxAuthResultsBytes]
	}
	var parsed ParsedAuthResults
	for index, segment := range splitOutsideQuotes(stripComments(value), ';') {
		fields := splitFields(segment)
		if len(fields) == 0 {
			continue
		}
		if index == 0 && !strings.Contains(fields[0], "=") {
			parsed.AuthservID = strings.ToLower(fields[0])
			continue
		}
		if result, ok := parseMethodResult(fields); ok {
			parsed.Results = append(parsed.Results, result)
		}
	}
	return parsed
}

// parseMethodResult reads "method=result" and the properties after it.
func parseMethodResult(fields []string) (MethodResult, bool) {
	method, result, found := strings.Cut(fields[0], "=")
	result = strings.ToLower(unquote(result))
	if !found || method == "" || result == "" {
		return MethodResult{}, false
	}
	entry := MethodResult{
		Method:     strings.ToLower(method),
		Result:     result,
		Properties: make(map[string]string),
	}
	for _, field := range fields[1:] {
		key, propertyValue, hasValue := strings.Cut(field, "=")
		if hasValue && key != "" {
			entry.Properties[strings.ToLower(key)] = unquote(propertyValue)
		}
	}
	return entry, true
}

func unquote(value string) string {
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		return value[1 : len(value)-1]
	}
	return value
}

// stripComments removes RFC 5322 comments (parenthesized, nestable, with
// backslash escapes) that are not inside a quoted string. Gmail, Outlook and
// Yahoo put free text in them, for example "(google.com: domain of ...)".
func stripComments(value string) string {
	var out strings.Builder
	depth := 0
	inQuotes := false
	escaped := false
	for _, char := range value {
		switch {
		case escaped:
			escaped = false
			if depth == 0 {
				out.WriteRune(char)
			}
		case char == '\\':
			escaped = true
			if depth == 0 {
				out.WriteRune(char)
			}
		case char == '"' && depth == 0:
			inQuotes = !inQuotes
			out.WriteRune(char)
		case char == '(' && !inQuotes:
			depth++
		case char == ')' && !inQuotes && depth > 0:
			depth--
			if depth == 0 {
				out.WriteRune(' ')
			}
		case depth == 0:
			out.WriteRune(char)
		}
	}
	return out.String()
}

// splitOutsideQuotes splits value at separator, except inside quotes.
func splitOutsideQuotes(value string, separator rune) []string {
	var parts []string
	var current strings.Builder
	inQuotes := false
	for _, char := range value {
		switch {
		case char == '"':
			inQuotes = !inQuotes
			current.WriteRune(char)
		case char == separator && !inQuotes:
			parts = append(parts, current.String())
			current.Reset()
		default:
			current.WriteRune(char)
		}
	}
	return append(parts, current.String())
}

// splitFields splits a segment at white space outside quotes.
func splitFields(segment string) []string {
	var fields []string
	var current strings.Builder
	inQuotes := false
	flush := func() {
		if current.Len() > 0 {
			fields = append(fields, current.String())
			current.Reset()
		}
	}
	for _, char := range segment {
		switch {
		case char == '"':
			inQuotes = !inQuotes
			current.WriteRune(char)
		case !inQuotes && (char == ' ' || char == '\t' || char == '\r' || char == '\n'):
			flush()
		default:
			current.WriteRune(char)
		}
	}
	flush()
	return fields
}

// AuthSummary is what the placement test records about the authentication
// of one received message.
type AuthSummary struct {
	// SPF, DKIM, DMARC and ARC are the result words ("pass", "fail",
	// "none", ...), or ResultMissing when the header has no such result.
	// DKIM is "pass" when any signature passed.
	SPF   string `json:"spf"`
	DKIM  string `json:"dkim"`
	DMARC string `json:"dmarc"`
	ARC   string `json:"arc"`
	// DKIMDomain is the signing domain (d=) of the passing signature that
	// aligns with the From domain, or of the first passing one.
	DKIMDomain string `json:"dkim_domain,omitempty"`
	// DKIMAligned is true when a passing signature's d= is in the same
	// organizational domain as the From domain (relaxed alignment).
	DKIMAligned bool `json:"dkim_aligned"`
	// SPFAligned is true when the SPF-checked domain is aligned with the
	// From domain (informational: DMARC needs only one of the two).
	SPFAligned bool `json:"spf_aligned"`
}

// Passed is true when SPF, DKIM and DMARC passed and the DKIM signature is
// aligned with the From domain: the bar of docs/DELIVERABILITY.md §7.
func (s AuthSummary) Passed() bool {
	return s.SPF == ResultPass && s.DKIM == ResultPass && s.DMARC == ResultPass && s.DKIMAligned
}

// SummarizeAuthentication reads the Authentication-Results headers of a
// message, newest first as they appear. With authservID set only headers of
// that receiving server count (it is the provider's own identity, so a
// header added by an earlier hop is ignored); otherwise the first header
// that has a DMARC result counts, or the first header when none has.
func SummarizeAuthentication(headers []string, fromDomain, authservID string) AuthSummary {
	summary := AuthSummary{SPF: ResultMissing, DKIM: ResultMissing, DMARC: ResultMissing, ARC: ResultMissing}
	chosen, found := chooseAuthResults(headers, authservID)
	if !found {
		return summary
	}
	for _, entry := range chosen.Results {
		switch entry.Method {
		case "spf":
			if summary.SPF == ResultMissing {
				summary.SPF = entry.Result
				summary.SPFAligned = alignedDomain(fromDomain, spfDomain(entry))
			}
		case "dmarc":
			if summary.DMARC == ResultMissing {
				summary.DMARC = entry.Result
			}
		case "arc":
			if summary.ARC == ResultMissing {
				summary.ARC = entry.Result
			}
		case "dkim":
			summary.addDKIM(entry, fromDomain)
		}
	}
	return summary
}

// addDKIM folds one signature result in: any pass makes DKIM pass, and an
// aligned pass is the one whose domain is reported.
func (s *AuthSummary) addDKIM(entry MethodResult, fromDomain string) {
	domain := dkimDomain(entry)
	switch {
	case entry.Result == ResultPass && alignedDomain(fromDomain, domain):
		s.DKIM, s.DKIMDomain, s.DKIMAligned = ResultPass, domain, true
	case entry.Result == ResultPass:
		s.DKIM = ResultPass
		if s.DKIMDomain == "" {
			s.DKIMDomain = domain
		}
	case s.DKIM == ResultMissing:
		s.DKIM = entry.Result
	}
}

func chooseAuthResults(headers []string, authservID string) (ParsedAuthResults, bool) {
	var first ParsedAuthResults
	haveFirst := false
	for _, header := range headers {
		parsed := ParseAuthenticationResults(header)
		if authservID != "" && !strings.EqualFold(parsed.AuthservID, authservID) {
			continue
		}
		if !haveFirst {
			first, haveFirst = parsed, true
		}
		for _, entry := range parsed.Results {
			if entry.Method == "dmarc" {
				return parsed, true
			}
		}
	}
	return first, haveFirst
}

// dkimDomain is header.d, or the domain of header.i ("@example.com" or
// "user@example.com").
func dkimDomain(entry MethodResult) string {
	if domain := strings.TrimSpace(entry.Properties["header.d"]); domain != "" {
		return strings.ToLower(domain)
	}
	identity := entry.Properties["header.i"]
	return strings.ToLower(identity[strings.LastIndex(identity, "@")+1:])
}

// spfDomain is the domain SPF checked: smtp.mailfrom, or smtp.helo.
func spfDomain(entry MethodResult) string {
	identity := entry.Properties["smtp.mailfrom"]
	if identity == "" {
		identity = entry.Properties["smtp.helo"]
	}
	return strings.ToLower(strings.Trim(identity[strings.LastIndex(identity, "@")+1:], "<>"))
}

// alignedDomain is DMARC relaxed alignment: both names have the same
// organizational domain.
func alignedDomain(fromDomain, checkedDomain string) bool {
	fromDomain = strings.ToLower(strings.TrimSuffix(fromDomain, "."))
	checkedDomain = strings.TrimSuffix(checkedDomain, ".")
	if fromDomain == "" || checkedDomain == "" {
		return false
	}
	if fromDomain == checkedDomain {
		return true
	}
	fromOrganization, err := publicsuffix.EffectiveTLDPlusOne(fromDomain)
	if err != nil {
		return false
	}
	checkedOrganization, err := publicsuffix.EffectiveTLDPlusOne(checkedDomain)
	return err == nil && fromOrganization == checkedOrganization
}
