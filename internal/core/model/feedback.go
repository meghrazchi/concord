package model

import (
	"net/netip"
	"time"
	"unicode/utf8"
)

// Deliverability feedback reports (docs/DELIVERABILITY.md §7): DMARC
// aggregate reports (RFC 7489 appendix C) and SMTP TLS reports (RFC 8460)
// that mailbox providers send to the rua addresses of a domain's DNS plan.
// Their content comes from the internet and is untrusted: the parsers in
// internal/core/feedback/report bound and validate every field before a
// value of these types exists.

// ReportKind names the report format.
type ReportKind string

// Report kinds.
const (
	// ReportDMARC is a DMARC aggregate report.
	ReportDMARC ReportKind = "dmarc"
	// ReportTLSRPT is an SMTP TLS report.
	ReportTLSRPT ReportKind = "tlsrpt"
)

// Valid reports whether k is a known kind.
func (k ReportKind) Valid() bool { return k == ReportDMARC || k == ReportTLSRPT }

// Bounds of a parsed report (also enforced by the database).
const (
	// MaxReportIDLength bounds a report ID (printable ASCII).
	MaxReportIDLength = 256
	// MaxReporterLength bounds the reporting organization's name (runes).
	MaxReporterLength = 256
	// MaxReportSpan is the longest period one report may cover.
	MaxReportSpan = 31 * 24 * time.Hour
	// ReportRetention is how long reports are kept (docs/COMPLIANCE.md §3:
	// 13 months), counted from the day a report's period begins.
	ReportRetention = 395 * 24 * time.Hour
	// MaxReportRows bounds the aggregated rows of one report (distinct
	// source IPs of a DMARC report, policy and result pairs of a TLS
	// report).
	MaxReportRows = 10000
	// MaxSummaryDays bounds the period of a summary.
	MaxSummaryDays = 400
	// DefaultSummaryDays is the period of a summary when none is asked.
	DefaultSummaryDays = 30
)

// DMARC dispositions (RFC 7489 appendix C, DispositionType).
const (
	DispositionNone       = "none"
	DispositionQuarantine = "quarantine"
	DispositionReject     = "reject"
)

// DMARCReport is a parsed DMARC aggregate report.
type DMARCReport struct {
	// ReportID is the reporter's report_id (printable ASCII, at most
	// MaxReportIDLength).
	ReportID string
	// Reporter is the reporting organization's org_name (control
	// characters removed, at most MaxReporterLength runes). Untrusted.
	Reporter string
	// Begin and End bound the reported period (UTC, Begin before End).
	Begin, End time.Time
	// Domain is the policy_published domain (lower case, no trailing dot).
	Domain string
	// Policy is the published p= (none, quarantine or reject).
	Policy string
	// Records are the report's rows.
	Records []DMARCRecord
}

// DMARCRecord is one row of a DMARC report: the messages one source IP
// sent with one header From domain and one evaluation outcome.
type DMARCRecord struct {
	// SourceIP is the connecting IP.
	SourceIP netip.Addr
	// Count is the number of messages (at least 1).
	Count int64
	// Disposition is none, quarantine or reject.
	Disposition string
	// DKIMAligned is policy_evaluated/dkim = pass (DKIM passed and aligned).
	DKIMAligned bool
	// SPFAligned is policy_evaluated/spf = pass (SPF passed and aligned).
	SPFAligned bool
	// HeaderFrom is identifiers/header_from (lower case).
	HeaderFrom string
}

// DMARCRow is the aggregate of one report for one source IP: what is
// stored and summed into summaries.
type DMARCRow struct {
	// Day is the UTC day the report period begins.
	Day time.Time
	// SourceIP is the connecting IP.
	SourceIP netip.Addr
	// Messages is the number of messages.
	Messages int64
	// DKIMPass counts messages with aligned DKIM pass.
	DKIMPass int64
	// SPFPass counts messages with aligned SPF pass.
	SPFPass int64
	// DMARCPass counts messages that passed DMARC (DKIM or SPF aligned).
	DMARCPass int64
	// None, Quarantine and Reject count the dispositions applied.
	None, Quarantine, Reject int64
}

// Failed is the number of messages that failed DMARC.
func (r DMARCRow) Failed() int64 { return r.Messages - r.DMARCPass }

// Add sums o into r (counts only).
func (r *DMARCRow) Add(o DMARCRow) {
	r.Messages += o.Messages
	r.DKIMPass += o.DKIMPass
	r.SPFPass += o.SPFPass
	r.DMARCPass += o.DMARCPass
	r.None += o.None
	r.Quarantine += o.Quarantine
	r.Reject += o.Reject
}

// TLS-RPT policy types (RFC 8460 §4.4).
const (
	TLSPolicySTS      = "sts"
	TLSPolicyTLSA     = "tlsa"
	TLSPolicyNoPolicy = "no-policy-found"
)

// TLSResultSuccess is the result type of successful sessions in a
// TLSRow.
const TLSResultSuccess = "success"

// TLSResultOther replaces a result type RFC 8460 §4.3 does not define.
const TLSResultOther = "other"

// TLSReport is a parsed SMTP TLS report.
type TLSReport struct {
	// ReportID is the report-id (printable ASCII, at most
	// MaxReportIDLength).
	ReportID string
	// Reporter is the organization-name (control characters removed, at
	// most MaxReporterLength runes). Untrusted.
	Reporter string
	// Begin and End bound the reported period (UTC, Begin before End).
	Begin, End time.Time
	// Policies are the per-policy results.
	Policies []TLSPolicyResult
}

// TLSPolicyResult is the result of one policy of a TLS report.
type TLSPolicyResult struct {
	// Type is sts, tlsa or no-policy-found.
	Type string
	// Domain is the policy-domain (lower case, no trailing dot).
	Domain string
	// Successful is total-successful-session-count.
	Successful int64
	// Failed is total-failure-session-count.
	Failed int64
	// Failures are the failure-details counts by result type (unknown
	// types become TLSResultOther), summed per type.
	Failures []TLSFailure
}

// TLSFailure counts failed sessions of one result type.
type TLSFailure struct {
	// ResultType is an RFC 8460 §4.3 result type or TLSResultOther.
	ResultType string
	// Sessions is failed-session-count.
	Sessions int64
}

// TLSRow is the aggregate of one report for one policy type and result
// type (TLSResultSuccess for the successful sessions).
type TLSRow struct {
	// Day is the UTC day the report period begins.
	Day time.Time
	// PolicyType is sts, tlsa or no-policy-found.
	PolicyType string
	// ResultType is TLSResultSuccess, an RFC 8460 result type or
	// TLSResultOther.
	ResultType string
	// Sessions is the number of sessions.
	Sessions int64
}

// FeedbackReport is the stored header of one ingested report.
type FeedbackReport struct {
	// ID is the stored report's ID.
	ID UUID
	// DomainID is the sending domain the report is about.
	DomainID DomainID
	// Kind is the format.
	Kind ReportKind
	// ReportID is the reporter's ID (the idempotency key with Reporter).
	ReportID string
	// Reporter is the reporting organization (untrusted).
	Reporter string
	// Begin and End bound the reported period.
	Begin, End time.Time
	// ReceivedAt is when it was ingested.
	ReceivedAt time.Time
}

// DMARCDay is one day of a DMARC summary: the counts of every report that
// began that day, per source IP.
type DMARCDay struct {
	// Day is the UTC day.
	Day time.Time
	// Total sums the day's rows.
	Total DMARCRow
	// Sources are the per-IP rows, most messages first.
	Sources []DMARCRow
}

// TLSDay is one day of a TLS report summary.
type TLSDay struct {
	// Day is the UTC day.
	Day time.Time
	// Successful sums the successful sessions.
	Successful int64
	// Failed sums the failed sessions.
	Failed int64
	// Results are the per policy and result type counts.
	Results []TLSRow
}

// FeedbackQuery selects the rows of one domain's summary.
type FeedbackQuery struct {
	// DomainID is the domain.
	DomainID DomainID
	// From is the first UTC day included.
	From time.Time
	// To is the last UTC day included.
	To time.Time
	// Limit bounds the rows returned.
	Limit int
}

// FeedbackIngest is the outcome of ingesting one report.
type FeedbackIngest string

// Ingest outcomes.
const (
	// IngestStored: the report was new and is stored.
	IngestStored FeedbackIngest = "stored"
	// IngestDuplicate: the report was stored before (same reporter and
	// report ID); nothing changed.
	IngestDuplicate FeedbackIngest = "duplicate"
	// IngestDropped: the report is well formed but not ours to keep (an
	// unknown or forged address token, a domain the token does not name, a
	// daily quota reached). Dropped reports are not retried.
	IngestDropped FeedbackIngest = "dropped"
)

// printableASCII reports whether s is non-empty printable ASCII.
func printableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Validate checks a report header before it is stored.
func (r FeedbackReport) Validate() error {
	switch {
	case r.ID == NilUUID:
		return Invalid("id", "is required")
	case !r.Kind.Valid():
		return Invalid("kind", "must be dmarc or tlsrpt")
	case !printableASCII(r.ReportID) || len(r.ReportID) > MaxReportIDLength:
		return Invalid("report_id", "must be 1-256 printable ASCII characters")
	case r.Reporter == "" || utf8.RuneCountInString(r.Reporter) > MaxReporterLength || !utf8.ValidString(r.Reporter):
		return Invalid("reporter", "must be 1-256 characters")
	case r.Begin.IsZero() || !r.Begin.Before(r.End) || r.End.Sub(r.Begin) > MaxReportSpan:
		return Invalid("period", "must begin before it ends and span at most 31 days")
	case r.ReceivedAt.IsZero():
		return Invalid("received_at", "is required")
	}
	if _, err := r.DomainID.UUID(); err != nil {
		return err
	}
	return nil
}

// Validate checks a DMARC row before it is stored.
func (r DMARCRow) Validate() error {
	switch {
	case !r.SourceIP.IsValid() || r.SourceIP.Zone() != "":
		return Invalid("source_ip", "must be an IP address")
	case !r.Day.Equal(Day(r.Day)):
		return Invalid("day", "must be a UTC midnight")
	case r.Messages < 1 || r.DKIMPass < 0 || r.SPFPass < 0 || r.DMARCPass < 0 || r.None < 0 ||
		r.Quarantine < 0 || r.Reject < 0:
		return Invalid("counts", "must not be negative (and messages at least 1)")
	case r.DKIMPass > r.Messages || r.SPFPass > r.Messages || r.DMARCPass > r.Messages ||
		r.None+r.Quarantine+r.Reject != r.Messages:
		return Invalid("counts", "must not exceed the messages, and the dispositions must sum to them")
	}
	return nil
}

// Validate checks a TLS row before it is stored.
func (r TLSRow) Validate() error {
	switch {
	case r.PolicyType != TLSPolicySTS && r.PolicyType != TLSPolicyTLSA && r.PolicyType != TLSPolicyNoPolicy:
		return Invalid("policy_type", "must be sts, tlsa or no-policy-found")
	case !printableASCII(r.ResultType) || len(r.ResultType) > 64:
		return Invalid("result_type", "must be 1-64 printable ASCII characters")
	case !r.Day.Equal(Day(r.Day)):
		return Invalid("day", "must be a UTC midnight")
	case r.Sessions < 0:
		return Invalid("sessions", "must not be negative")
	}
	return nil
}

// Validate checks a summary query.
func (q FeedbackQuery) Validate() error {
	if _, err := q.DomainID.UUID(); err != nil {
		return err
	}
	switch {
	case q.From.IsZero() || !q.From.Equal(Day(q.From)) || !q.To.Equal(Day(q.To)) || q.To.Before(q.From):
		return Invalid("days", "must be a range of UTC days")
	case q.Limit < 1:
		return Invalid("limit", "must be positive")
	}
	return nil
}
