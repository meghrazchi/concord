package reports_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/inbox/reports"
)

func TestKind(t *testing.T) {
	t.Parallel()
	addresses := reports.NewAddresses([]string{" Reports.Example. ", ""})
	cases := map[string]string{
		"dmarc+tok@reports.example":    reports.KindDMARC,
		"DMARC+Tok@REPORTS.EXAMPLE.":   reports.KindDMARC,
		"tlsrpt+t@reports.example":     reports.KindTLSRPT,
		"dmarc+@reports.example":       "",
		"dmarc@reports.example":        "",
		"dmarc+tok@other.example":      "",
		"ana@reports.example":          "",
		"@reports.example":             "",
		"noat":                         "",
		strings.Repeat("a", 260) + "@": "",
	}
	for in, want := range cases {
		assert.Equal(t, want, addresses.Kind(in), in)
	}
}

func TestExtract(t *testing.T) {
	t.Parallel()
	assert.Nil(t, reports.Extract(nil))
	att := func(ct, name string, data []byte) *mimeparse.Message {
		return &mimeparse.Message{Attachments: []mimeparse.Attachment{{ContentType: ct, Filename: name, Data: data}}}
	}
	assert.Equal(t, []byte("gz"), reports.Extract(att("application/gzip; name=x", "", []byte("gz"))))
	assert.Equal(t, []byte("z"), reports.Extract(att("application/octet-stream", "r.ZIP", []byte("z"))))
	assert.Nil(t, reports.Extract(att("image/png", "a.png", []byte("p"))))
	assert.Nil(t, reports.Extract(att("application/zip", "", nil)))
	assert.Nil(t, reports.Extract(att("application/zip", "", make([]byte, reports.MaxBytes+1))))
	assert.Equal(t, []byte("<feedback/>"), reports.Extract(&mimeparse.Message{Text: "\n<feedback/>\n"}))
	assert.Equal(t, []byte(`{"a":1}`), reports.Extract(&mimeparse.Message{Text: `{"a":1}`}))
	assert.Nil(t, reports.Extract(&mimeparse.Message{Text: "hello"}))
	assert.Nil(t, reports.Extract(&mimeparse.Message{}))
	assert.Nil(t, reports.Extract(&mimeparse.Message{Text: "<" + strings.Repeat("a", reports.MaxBytes)}))
}

type fakeIngester struct {
	resp *corev1.IngestReportResponse
	err  error
	got  *corev1.IngestReportRequest
}

func (f *fakeIngester) IngestReport(_ context.Context, r *connect.Request[corev1.IngestReportRequest]) (*connect.Response[corev1.IngestReportResponse], error) {
	f.got = r.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(f.resp), nil
}

func TestForward(t *testing.T) {
	t.Parallel()
	msg := &mimeparse.Message{Text: "<feedback/>"}
	cases := []struct {
		name    string
		f       *fakeIngester
		msg     *mimeparse.Message
		want    string
		wantErr error
	}{
		{"stored", &fakeIngester{resp: &corev1.IngestReportResponse{Outcome: corev1.IngestOutcome_INGEST_OUTCOME_STORED}}, msg, reports.OutcomeStored, nil},
		{"duplicate", &fakeIngester{resp: &corev1.IngestReportResponse{Outcome: corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE}}, msg, reports.OutcomeDuplicate, nil},
		{"dropped", &fakeIngester{resp: &corev1.IngestReportResponse{Outcome: corev1.IngestOutcome_INGEST_OUTCOME_DROPPED}}, msg, reports.OutcomeDropped, nil},
		{"invalid", &fakeIngester{err: connect.NewError(connect.CodeInvalidArgument, errors.New("x"))}, msg, reports.OutcomeInvalid, nil},
		{"unavailable", &fakeIngester{err: connect.NewError(connect.CodeUnavailable, errors.New("x"))}, msg, reports.OutcomeRetry, reports.ErrRetry},
		{"no report", &fakeIngester{}, &mimeparse.Message{Text: "hi"}, reports.OutcomeNoReport, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := reports.Forward(t.Context(), tc.f, "dmarc+t@r.example", tc.msg)
			assert.Equal(t, tc.want, out)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.want != reports.OutcomeNoReport {
				assert.Equal(t, "dmarc+t@r.example", tc.f.got.GetRecipient())
			}
		})
	}
}
