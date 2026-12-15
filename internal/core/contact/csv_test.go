package contact_test

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
)

func readRows(t *testing.T, text string) ([]contact.Row, int, error) {
	t.Helper()
	var rows []contact.Row
	total, err := contact.ReadCSV(strings.NewReader(text), epoch, func(row contact.Row) error {
		rows = append(rows, row)
		return nil
	})
	return rows, total, err
}

func TestReadCSVRows(t *testing.T) {
	t.Parallel()
	rows, total, err := readRows(t, "\xef\xbb\xbfEmail, Consent_Source ,CONSENT_AT,consent_ip,timezone,plan\r\n"+
		"Ada@Example.com,signup_form,2026-11-01T10:00:00+01:00,2001:0db8::1,Europe/Berlin,pro\r\n"+
		"\r\n"+
		"bob@example.com,import,2026-11-02,,,\r\n")
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, rows, 2)
	assert.Equal(t, "Ada@example.com", rows[0].Email)
	assert.Equal(t, time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), rows[0].Consent.At)
	assert.Equal(t, "2001:db8::1", rows[0].Consent.IP)
	assert.Equal(t, map[string]any{"plan": "pro"}, rows[0].Attributes)
	assert.Equal(t, 2, rows[0].Line)
	assert.Equal(t, 4, rows[1].Line)
	assert.Empty(t, rows[1].Attributes)
}

func TestReadCSVRowProblems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		row   string
		field string
		code  string
	}{
		{"bad email", "nope,import,2026-11-01,,,\n", "email", model.ImportRowInvalidEmail},
		{"missing consent time", "a@example.com,import,,,,\n", "consent_at", model.ImportRowInvalidConsent},
		{"consent time is not a date", "a@example.com,import,soon,,,\n", "consent_at", model.ImportRowInvalidConsent},
		{"consent in the future", "a@example.com,import,2027-01-01,,,\n", "consent_at", model.ImportRowInvalidConsent},
		{"missing consent source", "a@example.com,,2026-11-01,,,\n", "consent_source", model.ImportRowInvalidConsent},
		{"bad consent ip", "a@example.com,import,2026-11-01,300.1.1.1,,\n", "consent_ip", model.ImportRowInvalidConsent},
		{"bad timezone", "a@example.com,import,2026-11-01,,Mars/Base,\n", "timezone", model.ImportRowInvalidTimezone},
		{"too few cells", "a@example.com,import\n", "", model.ImportRowMalformed},
		{"too many cells", "a@example.com,import,2026-11-01,,,,x\n", "", model.ImportRowMalformed},
		{"oversized cell", "a@example.com,import,2026-11-01,,," + strings.Repeat("x", contact.MaxImportFieldBytes+1) + "\n", "", model.ImportRowMalformed},
		{"bare quote", "a@example.com,imp\"ort,2026-11-01,,,\n", "", model.ImportRowMalformed},
		{"invalid UTF-8", "a@example.com,import,2026-11-01,,,\xff\n", "", model.ImportRowMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rows, _, err := readRows(t, importHeader+tt.row)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].Problem)
			assert.Equal(t, tt.code, rows[0].Problem.Code)
			assert.Equal(t, tt.field, rows[0].Problem.Field)
			assert.Equal(t, 2, rows[0].Problem.Row)
		})
	}
}

func TestReadCSVRefusesWholeFiles(t *testing.T) {
	t.Parallel()
	manyColumns := "email,consent_source,consent_at," + strings.Repeat("c,", contact.MaxImportColumns) + "z\n"
	tests := []struct {
		name string
		text string
		code string
	}{
		{"empty", "", model.ImportFailureNoData},
		{"header only", "email,consent_source,consent_at\n", model.ImportFailureNoData},
		{"no consent column", "email,consent_source\na@example.com,import\n", model.ImportFailureMissingColumns},
		{"no email column", "consent_source,consent_at\nimport,2026-11-01\n", model.ImportFailureMissingColumns},
		{"repeated column", "email,email,consent_source,consent_at\n", model.ImportFailureMissingColumns},
		{"unusable column name", "email,consent_source,consent_at,first name\n", model.ImportFailureMissingColumns},
		{"too many columns", manyColumns, model.ImportFailureMissingColumns},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := readRows(t, tt.text)
			require.Error(t, err)
			assert.Equal(t, tt.code, contact.FailureCode(err))
		})
	}
	assert.Empty(t, contact.FailureCode(io.ErrUnexpectedEOF))
}

func TestReadCSVLimits(t *testing.T) {
	t.Parallel()
	var rows strings.Builder
	rows.WriteString("email,consent_source,consent_at\n")
	for range contact.MaxImportRows + 1 {
		rows.WriteString("a@example.com,import,2026-11-01\n")
	}
	total, err := contact.ReadCSV(strings.NewReader(rows.String()), epoch, func(contact.Row) error { return nil })
	assert.Equal(t, model.ImportFailureTooManyRows, contact.FailureCode(err))
	assert.Greater(t, total, contact.MaxImportRows)

	huge := io.MultiReader(strings.NewReader("email,consent_source,consent_at\n"), io.LimitReader(zeroes{}, contact.MaxImportBytes+10))
	_, err = contact.ReadCSV(huge, epoch, func(contact.Row) error { return nil })
	assert.Equal(t, model.ImportFailureTooLarge, contact.FailureCode(err))

	_, err = contact.ReadCSV(iotest.ErrReader(io.ErrClosedPipe), epoch, func(contact.Row) error { return nil })
	require.ErrorIs(t, err, io.ErrClosedPipe, "a failing source is not a refusal of the file; the runner reports it as unreadable")
	assert.Empty(t, contact.FailureCode(err))
}

type zeroes struct{}

func (zeroes) Read(buffer []byte) (int, error) {
	for i := range buffer {
		buffer[i] = 'a'
	}
	return len(buffer), nil
}

func TestReadCSVStopsWhenTheConsumerFails(t *testing.T) {
	t.Parallel()
	stop := io.ErrShortWrite
	_, err := contact.ReadCSV(strings.NewReader(importHeader+"a@example.com,import,2026-11-01,,,\n"), epoch,
		func(contact.Row) error { return stop })
	require.ErrorIs(t, err, stop)
	assert.Empty(t, contact.FailureCode(err))
}

func TestValidateHeader(t *testing.T) {
	t.Parallel()
	require.NoError(t, contact.ValidateHeader([]byte(importHeader)))
	require.NoError(t, contact.ValidateHeader([]byte("email,consent_source,consent_at\na@example.com,x")))
	require.Error(t, contact.ValidateHeader([]byte("email\n")))
	require.Error(t, contact.ValidateHeader(nil))
}

func FuzzReadCSV(f *testing.F) {
	f.Add([]byte(importHeader + "ada@example.com,signup_form,2026-11-01T10:00:00Z,203.0.113.7,Europe/Berlin,Ada\n"))
	f.Add([]byte("email,consent_source,consent_at\n\"a@example.com\",import,2026-11-01\n,,\n\"unterminated"))
	f.Add([]byte("\xef\xbb\xbfemail;consent_source;consent_at\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		total, err := contact.ReadCSV(strings.NewReader(string(data)), epoch, func(row contact.Row) error {
			if row.Problem != nil {
				assert.NotEmpty(t, row.Problem.Code)
				return nil
			}
			// A row the parser accepts satisfies every rule of an upsert.
			_, normalizeErr := model.NormalizeEmail(row.Email)
			require.NoError(t, normalizeErr)
			require.NoError(t, row.Consent.Validate(epoch))
			require.NoError(t, model.ValidateTimezone(row.Timezone))
			require.NoError(t, model.ValidateContactAttributes(row.Attributes))
			return nil
		})
		assert.GreaterOrEqual(t, total, 0)
		if err != nil {
			assert.NotEmpty(t, contact.FailureCode(err), "only whole-file refusals are returned")
		}
	})
}
