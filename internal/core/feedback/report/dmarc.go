package report

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// XML limits of a DMARC report, checked while streaming before anything is
// decoded.
const (
	// MaxXMLDepth bounds element nesting (a report needs 5 levels).
	MaxXMLDepth = 16
	// MaxXMLElements bounds the elements of a document (a record has
	// about 15 elements, so MaxRecords fit with room for extensions).
	MaxXMLElements = 1 << 20
	// MaxXMLAttributes bounds the attributes of one element.
	MaxXMLAttributes = 32
	// MaxXMLText bounds one text run or attribute value in bytes.
	MaxXMLText = 64 << 10
	// MaxRecordCount bounds the message count of one record.
	MaxRecordCount = 1_000_000_000
)

// ParseDMARC parses a DMARC aggregate report (RFC 7489 appendix C; the
// dmarc-2.0 namespace of later drafts is accepted too) received at now.
// It refuses documents with a DOCTYPE or other directive, processing
// instructions other than the XML declaration, undeclared entities, more
// than one root element, or past the XML limits, and validates every
// field it keeps. Unknown elements (extensions, auth_results) are skipped.
// Errors match model.ErrInvalid.
func ParseDMARC(data []byte, now time.Time) (model.DMARCReport, error) {
	if len(data) > MaxDecodedBytes {
		return model.DMARCReport{}, model.Invalid("data", "decompresses to more than 32 MiB")
	}
	if err := scanXML(data); err != nil {
		return model.DMARCReport{}, err
	}
	var doc xmlFeedback
	if err := newXMLDecoder(data).Decode(&doc); err != nil {
		return model.DMARCReport{}, model.Invalid("feedback", "is not a valid DMARC aggregate report")
	}
	return doc.validate(now)
}

// newXMLDecoder is a strict decoder that knows only the predefined entities
// and accepts only UTF-8 (or its ASCII subset).
func newXMLDecoder(data []byte) *xml.Decoder {
	decoder := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, utf8BOM)))
	decoder.Strict = true
	decoder.Entity = nil
	decoder.CharsetReader = func(charset string, r io.Reader) (io.Reader, error) {
		switch strings.ToLower(charset) {
		case "us-ascii", "ascii":
			return r, nil
		default:
			return nil, errors.New("unsupported charset")
		}
	}
	return decoder
}

// xmlScan holds the counters of scanXML.
type xmlScan struct {
	depth, elements, roots, records int
}

// scanXML streams the document once and enforces the limits and the
// structural rules before any of it is decoded into values.
func scanXML(data []byte) error {
	d := newXMLDecoder(data)
	var scan xmlScan
	for first := true; ; first = false {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return model.Invalid("feedback", "is not well-formed XML")
		}
		if err := scan.token(tok, first); err != nil {
			return err
		}
	}
	if scan.roots != 1 {
		return model.Invalid("feedback", "is required")
	}
	return nil
}

// token checks one token.
func (s *xmlScan) token(tok xml.Token, first bool) error {
	switch element := tok.(type) {
	case xml.StartElement:
		return s.start(element)
	case xml.EndElement:
		s.depth--
	case xml.CharData:
		if len(element) > MaxXMLText {
			return model.Invalid("feedback", "has a text that is too long")
		}
		if s.depth == 0 && len(bytes.TrimSpace(element)) > 0 {
			return model.Invalid("feedback", "has text outside the root element")
		}
	case xml.Directive:
		return model.Invalid("feedback", "must not contain a DOCTYPE or other directive")
	case xml.ProcInst:
		if !first || element.Target != "xml" {
			return model.Invalid("feedback", "must not contain processing instructions")
		}
	case xml.Comment:
	}
	return nil
}

// start checks a start element.
func (s *xmlScan) start(element xml.StartElement) error {
	if s.depth == 0 {
		s.roots++
		if s.roots > 1 || element.Name.Local != "feedback" {
			return model.Invalid("feedback", "must be the only root element")
		}
	}
	if s.depth == 1 && element.Name.Local == "record" {
		s.records++
		if s.records > MaxRecords {
			return model.Invalid("record", "too many records")
		}
	}
	s.depth++
	s.elements++
	switch {
	case s.depth > MaxXMLDepth:
		return model.Invalid("feedback", "is nested too deeply")
	case s.elements > MaxXMLElements:
		return model.Invalid("feedback", "has too many elements")
	case len(element.Attr) > MaxXMLAttributes:
		return model.Invalid("feedback", "has an element with too many attributes")
	}
	for _, a := range element.Attr {
		if len(a.Value) > MaxXMLText {
			return model.Invalid("feedback", "has an attribute value that is too long")
		}
	}
	return nil
}

type xmlFeedback struct {
	XMLName  xml.Name `xml:"feedback"`
	Metadata struct {
		OrgName   string `xml:"org_name"`
		ReportID  string `xml:"report_id"`
		DateRange struct {
			Begin string `xml:"begin"`
			End   string `xml:"end"`
		} `xml:"date_range"`
	} `xml:"report_metadata"`
	Policy struct {
		Domain string `xml:"domain"`
		P      string `xml:"p"`
	} `xml:"policy_published"`
	Records []xmlRecord `xml:"record"`
}

type xmlRecord struct {
	Row struct {
		SourceIP string `xml:"source_ip"`
		Count    string `xml:"count"`
		Eval     struct {
			Disposition string `xml:"disposition"`
			DKIM        string `xml:"dkim"`
			SPF         string `xml:"spf"`
		} `xml:"policy_evaluated"`
	} `xml:"row"`
	Identifiers struct {
		HeaderFrom string `xml:"header_from"`
	} `xml:"identifiers"`
}

func (doc *xmlFeedback) validate(now time.Time) (model.DMARCReport, error) {
	var (
		parsed model.DMARCReport
		err    error
	)
	metadata := &doc.Metadata
	if parsed.Reporter, err = reporterName("org_name", metadata.OrgName); err != nil {
		return model.DMARCReport{}, err
	}
	if parsed.ReportID, err = reportID("report_id", metadata.ReportID); err != nil {
		return model.DMARCReport{}, err
	}
	begin, err := unixSeconds("date_range.begin", metadata.DateRange.Begin)
	if err != nil {
		return model.DMARCReport{}, err
	}
	end, err := unixSeconds("date_range.end", metadata.DateRange.End)
	if err != nil {
		return model.DMARCReport{}, err
	}
	if parsed.Begin, parsed.End, err = period(begin, end, now); err != nil {
		return model.DMARCReport{}, err
	}
	if parsed.Domain, err = domainName("policy_published.domain", doc.Policy.Domain); err != nil {
		return model.DMARCReport{}, err
	}
	if parsed.Policy, err = disposition("policy_published.p", doc.Policy.P); err != nil {
		return model.DMARCReport{}, err
	}
	if len(doc.Records) > MaxRecords {
		return model.DMARCReport{}, model.Invalid("record", "too many records")
	}
	parsed.Records = make([]model.DMARCRecord, 0, len(doc.Records))
	for i := range doc.Records {
		rec, err := doc.Records[i].validate()
		if err != nil {
			return model.DMARCReport{}, err
		}
		parsed.Records = append(parsed.Records, rec)
	}
	return parsed, nil
}

func (x *xmlRecord) validate() (model.DMARCRecord, error) {
	var (
		rec model.DMARCRecord
		err error
	)
	ip, err := netip.ParseAddr(strings.TrimSpace(x.Row.SourceIP))
	if err != nil || ip.Zone() != "" {
		return model.DMARCRecord{}, model.Invalid("record.row.source_ip", "is not an IP address")
	}
	rec.SourceIP = ip.Unmap()
	n, err := strconv.ParseInt(strings.TrimSpace(x.Row.Count), 10, 64)
	if err != nil || n < 1 || n > MaxRecordCount {
		return model.DMARCRecord{}, model.Invalid("record.row.count", "must be a whole number from 1 to 1000000000")
	}
	rec.Count = n
	if rec.Disposition, err = disposition("record.row.policy_evaluated.disposition", x.Row.Eval.Disposition); err != nil {
		return model.DMARCRecord{}, err
	}
	if rec.DKIMAligned, err = passFail("record.row.policy_evaluated.dkim", x.Row.Eval.DKIM); err != nil {
		return model.DMARCRecord{}, err
	}
	if rec.SPFAligned, err = passFail("record.row.policy_evaluated.spf", x.Row.Eval.SPF); err != nil {
		return model.DMARCRecord{}, err
	}
	if rec.HeaderFrom, err = domainName("record.identifiers.header_from", x.Identifiers.HeaderFrom); err != nil {
		return model.DMARCRecord{}, err
	}
	return rec, nil
}

// unixSeconds parses a date_range bound.
func unixSeconds(field, s string) (time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	// Year 1970 to 9999: anything else is refused by period anyway, and
	// this keeps time arithmetic far from overflow.
	if err != nil || n < 0 || n > 253402300799 {
		return time.Time{}, model.Invalid(field, "must be a Unix time in seconds")
	}
	return time.Unix(n, 0).UTC(), nil
}

// disposition checks a DMARC policy or disposition.
func disposition(field, s string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case model.DispositionNone, model.DispositionQuarantine, model.DispositionReject:
		return v, nil
	default:
		return "", model.Invalid(field, "must be none, quarantine or reject")
	}
}

// passFail checks a policy_evaluated result.
func passFail(field, s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pass":
		return true, nil
	case "fail":
		return false, nil
	default:
		return false, model.Invalid(field, "must be pass or fail")
	}
}
