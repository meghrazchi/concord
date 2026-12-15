package contact

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Limits of an import file.
const (
	// MaxImportBytes bounds an uploaded file.
	MaxImportBytes = 8 << 20
	// MaxImportRows bounds the data rows of a file.
	MaxImportRows = 100_000
	// MaxImportColumns bounds the columns of a file.
	MaxImportColumns = 50
	// MaxImportFieldBytes bounds one cell.
	MaxImportFieldBytes = 1024
)

// Column names the importer understands; every other column is an
// attribute.
const (
	columnEmail         = "email"
	columnConsentSource = "consent_source"
	columnConsentAt     = "consent_at"
	columnConsentIP     = "consent_ip"
	columnTimezone      = "timezone"
)

var requiredColumns = []string{columnEmail, columnConsentSource, columnConsentAt}

var columnNameRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,63}$`)

// Failure of a whole file; Code is a model.ImportFailure* classification.
type fileError struct{ code string }

func (e *fileError) Error() string { return "contact import: " + e.code }

// FailureCode returns the failure classification of an error returned by
// ReadCSV, or "" when err is not a refusal of the whole file.
func FailureCode(err error) string {
	var failure *fileError
	if errors.As(err, &failure) {
		return failure.code
	}
	return ""
}

// Row is one data row of an import file, parsed and validated.
type Row struct {
	// Line is the 1-based line of the file (the header is line 1).
	Line int
	// Email is the normalized address.
	Email string
	// Attributes are the non-reserved columns, as text.
	Attributes map[string]any
	// Timezone is the IANA name; empty when the column is absent or empty.
	Timezone string
	// Consent is the provenance of the row.
	Consent model.Consent
	// Problem is set when the row is refused; the other fields are then
	// not meaningful.
	Problem *model.ImportRowError
}

// Header describes the columns of a file.
type Header struct {
	index      map[string]int
	attributes []int
	names      []string
}

// parseHeader checks the first record: required columns present, names
// valid and unique, at most MaxImportColumns.
func parseHeader(record []string) (*Header, error) {
	if len(record) == 0 || len(record) > MaxImportColumns {
		return nil, &fileError{code: model.ImportFailureMissingColumns}
	}
	header := &Header{index: make(map[string]int, len(record)), names: make([]string, len(record))}
	for position, raw := range record {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\xef\xbb\xbf")))
		if !columnNameRE.MatchString(name) {
			return nil, &fileError{code: model.ImportFailureMissingColumns}
		}
		if _, repeated := header.index[name]; repeated {
			return nil, &fileError{code: model.ImportFailureMissingColumns}
		}
		header.index[name] = position
		header.names[position] = name
		switch name {
		case columnEmail, columnConsentSource, columnConsentAt, columnConsentIP, columnTimezone:
		default:
			header.attributes = append(header.attributes, position)
		}
	}
	for _, required := range requiredColumns {
		if _, present := header.index[required]; !present {
			return nil, &fileError{code: model.ImportFailureMissingColumns}
		}
	}
	return header, nil
}

// ValidateHeader checks the header line of a file without reading the rest:
// the importer refuses a file without the consent columns before it is
// stored.
func ValidateHeader(content []byte) error {
	reader := csv.NewReader(bytes.NewReader(content))
	reader.FieldsPerRecord = -1
	record, err := reader.Read()
	if err != nil {
		return &fileError{code: model.ImportFailureMissingColumns}
	}
	_, err = parseHeader(record)
	return err
}

// ReadCSV streams a CSV file: it reads one record at a time (the file is
// never held in memory), validates each row and calls yield with it, in file
// order. It returns the number of data rows read. A refusal of the whole
// file (no header, a missing consent column, more than MaxImportRows rows,
// more than MaxImportBytes bytes, an unreadable stream) is an error for
// which FailureCode is not empty; an error from yield stops the read and is
// returned unchanged. Problems of single rows are not errors: they reach
// yield as a Row with Problem set.
func ReadCSV(source io.Reader, now time.Time, yield func(Row) error) (int, error) {
	limited := &limitedReader{source: source, remaining: MaxImportBytes}
	reader := csv.NewReader(bufio.NewReader(limited))
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	first, err := reader.Read()
	if err != nil {
		return 0, readFailure(limited, err, model.ImportFailureNoData)
	}
	header, err := parseHeader(first)
	if err != nil {
		return 0, err
	}
	rows := 0
	for {
		record, err := reader.Read()
		var syntax *csv.ParseError
		switch {
		case errors.Is(err, io.EOF):
			if rows == 0 {
				return 0, &fileError{code: model.ImportFailureNoData}
			}
			return rows, nil
		case errors.As(err, &syntax):
			rows++
			if rows > MaxImportRows {
				return rows, &fileError{code: model.ImportFailureTooManyRows}
			}
			row := Row{Line: syntax.StartLine, Problem: &model.ImportRowError{Row: syntax.StartLine, Code: model.ImportRowMalformed}}
			if err := yield(row); err != nil {
				return rows, err
			}
			continue
		case err != nil:
			return rows, readFailure(limited, err, model.ImportFailureUnreadable)
		}
		if isBlank(record) {
			continue
		}
		rows++
		if rows > MaxImportRows {
			return rows, &fileError{code: model.ImportFailureTooManyRows}
		}
		line, _ := reader.FieldPos(0)
		if err := yield(header.row(line, record, now)); err != nil {
			return rows, err
		}
	}
}

// limitedReader reads at most remaining bytes and then fails with
// errTooLarge, unlike io.LimitedReader, which looks like a clean end.
type limitedReader struct {
	source    io.Reader
	remaining int64
}

var errTooLarge = errors.New("contact import: file too large")

func (r *limitedReader) Read(buffer []byte) (int, error) {
	if r.remaining <= 0 {
		var probe [1]byte
		count, err := r.source.Read(probe[:])
		switch {
		case count > 0:
			return 0, errTooLarge
		case err != nil && !errors.Is(err, io.EOF):
			return 0, err //nolint:wrapcheck // the csv reader classifies it
		}
		return 0, io.EOF
	}
	if int64(len(buffer)) > r.remaining {
		buffer = buffer[:r.remaining]
	}
	count, err := r.source.Read(buffer)
	r.remaining -= int64(count)
	return count, err //nolint:wrapcheck // the csv reader classifies it
}

func readFailure(limited *limitedReader, err error, fallback string) error {
	if errors.Is(err, errTooLarge) || limited.remaining < 0 {
		return &fileError{code: model.ImportFailureTooLarge}
	}
	var syntax *csv.ParseError
	switch {
	case errors.Is(err, io.EOF):
		return &fileError{code: fallback}
	case errors.As(err, &syntax):
		return &fileError{code: model.ImportFailureUnreadable} // a header that is not CSV
	}
	return fmt.Errorf("contact import: reading: %w", err)
}

func isBlank(record []string) bool {
	for _, cell := range record {
		if strings.TrimSpace(cell) != "" {
			return false
		}
	}
	return true
}

// row validates one record against the header.
func (h *Header) row(line int, record []string, now time.Time) Row {
	reject := func(field, code string) Row {
		return Row{Line: line, Problem: &model.ImportRowError{Row: line, Field: field, Code: code}}
	}
	if len(record) != len(h.names) {
		return reject("", model.ImportRowMalformed)
	}
	for _, cell := range record {
		if len(cell) > MaxImportFieldBytes || !utf8.ValidString(cell) || strings.ContainsRune(cell, 0) {
			return reject("", model.ImportRowMalformed)
		}
	}
	cell := func(name string) string {
		position, present := h.index[name]
		if !present {
			return ""
		}
		return strings.TrimSpace(record[position])
	}
	email, err := model.NormalizeEmail(cell(columnEmail))
	if err != nil {
		return reject(columnEmail, model.ImportRowInvalidEmail)
	}
	consent, field, err := consentOf(cell, now)
	if err != nil {
		return reject(field, model.ImportRowInvalidConsent)
	}
	timezone := cell(columnTimezone)
	if err := model.ValidateTimezone(timezone); err != nil {
		return reject(columnTimezone, model.ImportRowInvalidTimezone)
	}
	attributes := make(map[string]any, len(h.attributes))
	for _, position := range h.attributes {
		if value := strings.TrimSpace(record[position]); value != "" {
			attributes[h.names[position]] = value
		}
	}
	if err := model.ValidateContactAttributes(attributes); err != nil {
		return reject("", model.ImportRowInvalidAttrs)
	}
	return Row{Line: line, Email: email, Attributes: attributes, Timezone: timezone, Consent: consent}
}

// consentOf reads and validates the consent columns of a row. On failure it
// names the column at fault.
func consentOf(cell func(string) string, now time.Time) (model.Consent, string, error) {
	consentAt, err := parseConsentTime(cell(columnConsentAt))
	if err != nil {
		return model.Consent{}, columnConsentAt, err
	}
	consentIP, err := model.NormalizeConsentIP(cell(columnConsentIP))
	if err != nil {
		return model.Consent{}, columnConsentIP, fmt.Errorf("consent ip: %w", err)
	}
	consent := model.Consent{Source: cell(columnConsentSource), At: consentAt, IP: consentIP}
	if err := consent.Validate(now); err != nil {
		field := columnConsentSource
		if consent.Source != "" {
			field = columnConsentAt
		}
		return model.Consent{}, field, fmt.Errorf("consent: %w", err)
	}
	return consent, "", nil
}

// parseConsentTime reads an RFC 3339 time or a date (UTC midnight).
func parseConsentTime(text string) (time.Time, error) {
	if at, err := time.Parse(time.RFC3339, text); err == nil {
		return at.UTC(), nil
	}
	at, err := time.Parse(time.DateOnly, text)
	if err != nil {
		return time.Time{}, model.Invalid(columnConsentAt, "must be an RFC 3339 time or a date")
	}
	return at.UTC(), nil
}
