package report

import (
	"strings"
	"time"
	"unicode"

	"github.com/meghrazchi/concord/internal/core/model"
)

// maxFutureSkew is how far past now a report period may end (clock skew of
// the reporter).
const maxFutureSkew = 24 * time.Hour

// utf8RuneSelf is the first byte value that is not ASCII.
const utf8RuneSelf = 0x80

// reporterName sanitizes the reporting organization's name: invalid UTF-8,
// control and format characters (including bidirectional overrides and
// zero-width characters) are removed, white space is trimmed, and the
// result is cut to model.MaxReporterLength runes. Empty is an error.
func reporterName(field, s string) (string, error) {
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n == model.MaxReporterLength {
			break
		}
		b.WriteRune(r)
		n++
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", model.Invalid(field, "is required")
	}
	return out, nil
}

// reportID checks a report ID: trimmed, 1 to model.MaxReportIDLength
// printable ASCII characters.
func reportID(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", model.Invalid(field, "is required")
	}
	if len(s) > model.MaxReportIDLength {
		return "", model.Invalid(field, "is too long")
	}
	for i := range len(s) {
		if c := s[i]; c < 0x20 || c > 0x7e {
			return "", model.Invalid(field, "must be printable ASCII")
		}
	}
	return s, nil
}

// domainName normalizes a DNS name (lower case, no trailing dot) and checks
// that it is an LDH name of at least two labels, at most 253 bytes, with
// labels of 1 to 63 characters that neither start nor end with a hyphen.
func domainName(field, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", model.Invalid(field, "is required")
	}
	// Lower-case only after refusing non-ASCII: strings.ToLower maps some
	// non-ASCII runes (U+212A KELVIN SIGN) to ASCII letters.
	for i := range len(s) {
		if s[i] >= utf8RuneSelf {
			return "", model.Invalid(field, "is not a valid domain name")
		}
	}
	s = strings.TrimSuffix(strings.ToLower(s), ".")
	if s == "" || len(s) > 253 {
		return "", model.Invalid(field, "is not a valid domain name")
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return "", model.Invalid(field, "is not a valid domain name")
	}
	for _, l := range labels {
		if !ldhLabel(l) {
			return "", model.Invalid(field, "is not a valid domain name")
		}
	}
	return s, nil
}

// ldhLabel reports whether l is a lower-case LDH label of 1 to 63
// characters that neither starts nor ends with a hyphen.
func ldhLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := range len(l) {
		c := l[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// period checks a report period against now: begin before end, at most
// model.MaxReportSpan long, beginning no earlier than the retention allows
// and ending no later than a day after now.
func period(begin, end, now time.Time) (from, to time.Time, err error) {
	begin, end = begin.UTC(), end.UTC()
	switch {
	case !begin.Before(end):
		return time.Time{}, time.Time{}, model.Invalid("date_range", "must begin before it ends")
	case end.Sub(begin) > model.MaxReportSpan:
		return time.Time{}, time.Time{}, model.Invalid("date_range", "covers more than 31 days")
	case begin.Before(now.Add(-model.ReportRetention)):
		return time.Time{}, time.Time{}, model.Invalid("date_range", "is older than the report retention")
	case end.After(now.Add(maxFutureSkew)):
		return time.Time{}, time.Time{}, model.Invalid("date_range", "ends in the future")
	}
	return begin, end, nil
}

// isWithin reports whether name is domain or one of its subdomains.
func isWithin(name, domain string) bool {
	return name == domain || strings.HasSuffix(name, "."+domain)
}
