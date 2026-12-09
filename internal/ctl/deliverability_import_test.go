package ctl_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/ctl"
)

const reportsToken = "reports-token-0123456789abcdefghijklmn"

// fakeIngest is a FeedbackIngestService that records its last request.
type fakeIngest struct {
	corev1connect.UnimplementedFeedbackIngestServiceHandler
	outcome corev1.IngestOutcome
	err     error
	auth    string
	got     *corev1.IngestReportRequest
}

func (f *fakeIngest) IngestReport(_ context.Context, req *connect.Request[corev1.IngestReportRequest]) (*connect.Response[corev1.IngestReportResponse], error) {
	f.auth = req.Header().Get("Authorization")
	f.got = req.Msg
	if f.err != nil {
		return nil, f.err
	}
	return connect.NewResponse(&corev1.IngestReportResponse{Outcome: f.outcome, Kind: "dmarc"}), nil
}

func ingestServer(t *testing.T, f *fakeIngest) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewFeedbackIngestServiceHandler(f))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestImportReport(t *testing.T) {
	t.Parallel()
	file := writeFile(t, "report.xml.gz", "\x1f\x8bpretend")
	const rcpt = "dmarc+abc@dmarc.concord.example"
	for _, tc := range []struct {
		outcome corev1.IngestOutcome
		want    string
	}{
		{corev1.IngestOutcome_INGEST_OUTCOME_STORED, "stored: dmarc report\n"},
		{corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE, "duplicate: dmarc report\n"},
		{corev1.IngestOutcome_INGEST_OUTCOME_DROPPED, "dropped: dmarc report\n"},
	} {
		f := &fakeIngest{outcome: tc.outcome}
		d := deliv{t: t, env: map[string]string{"CONCORD_CORE_URL": ingestServer(t, f) + "/", "CONCORD_REPORTS_TOKEN": reportsToken}}
		code, out, errOut := d.run("import-report", "--recipient", " "+rcpt+" ", file)
		assert.Equal(t, ctl.ExitOK, code, errOut)
		assert.Equal(t, tc.want, out)
		assert.Equal(t, "Bearer "+reportsToken, f.auth)
		require.NotNil(t, f.got)
		assert.Equal(t, rcpt, f.got.GetRecipient())
		assert.Equal(t, "\x1f\x8bpretend", string(f.got.GetData()))
	}

	// Errors from the core, and no outcome.
	f := &fakeIngest{err: connect.NewError(connect.CodeInvalidArgument, assert.AnError)}
	harness := deliv{t: t, env: map[string]string{"CONCORD_CORE_URL": ingestServer(t, f), "CONCORD_REPORTS_TOKEN": reportsToken}}
	code, _, errOut := harness.run("import-report", "--recipient", rcpt, file)
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "invalid_argument")
	assert.NotContains(t, errOut, reportsToken)

	f = &fakeIngest{}
	harness.env["CONCORD_CORE_URL"] = ingestServer(t, f)
	code, _, errOut = harness.run("import-report", "--recipient", rcpt, file)
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "no outcome")

	// Unreachable core.
	harness.env["CONCORD_CORE_URL"] = "http://127.0.0.1:1"
	harness.hc = &http.Client{}
	code, _, errOut = harness.run("import-report", "--recipient", rcpt, file)
	assert.Equal(t, ctl.ExitError, code)
	assert.Contains(t, errOut, "the core refused the report")
}

func TestImportReportConfigAndFile(t *testing.T) {
	t.Parallel()
	file := writeFile(t, "r.json", "{}")
	big := filepath.Join(t.TempDir(), "big")
	require.NoError(t, os.WriteFile(big, []byte(strings.Repeat("x", ctl.MaxReportFileBytes+1)), 0o600))
	empty := writeFile(t, "empty", "")
	good := map[string]string{"CONCORD_CORE_URL": "http://localhost:8080", "CONCORD_REPORTS_TOKEN": reportsToken}
	cases := []struct {
		name string
		env  map[string]string
		file string
		code int
		want string
	}{
		{"no url", map[string]string{"CONCORD_REPORTS_TOKEN": reportsToken}, file, ctl.ExitUsage, "CONCORD_CORE_URL must be"},
		{"bad scheme", map[string]string{"CONCORD_CORE_URL": "ftp://x", "CONCORD_REPORTS_TOKEN": reportsToken}, file, ctl.ExitUsage, "CONCORD_CORE_URL must be"},
		{"userinfo", map[string]string{"CONCORD_CORE_URL": "http://u:p@x", "CONCORD_REPORTS_TOKEN": reportsToken}, file, ctl.ExitUsage, "CONCORD_CORE_URL must be"},
		{"short token", map[string]string{"CONCORD_CORE_URL": "http://x", "CONCORD_REPORTS_TOKEN": "short"}, file, ctl.ExitUsage, "CONCORD_REPORTS_TOKEN must be set"},
		{"missing file", good, filepath.Join(t.TempDir(), "nope"), ctl.ExitError, "report file:"},
		{"too big", good, big, ctl.ExitError, "larger than 10 MiB"},
		{"empty", good, empty, ctl.ExitError, "empty"},
	}
	for _, tc := range cases {
		d := deliv{t: t, env: tc.env}
		code, _, errOut := d.run("import-report", "--recipient", "a@b.example", tc.file)
		assert.Equal(t, tc.code, code, tc.name)
		assert.Contains(t, errOut, tc.want, tc.name)
		assert.NotContains(t, errOut, "short", tc.name)
	}
	// No LookupEnv at all.
	code := ctl.RunIO(t.Context(), []string{"deliverability", "import-report", "--recipient", "a@b", file},
		ctl.IO{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}})
	assert.Equal(t, ctl.ExitUsage, code)
}
