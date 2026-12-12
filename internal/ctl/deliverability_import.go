package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// Environment variables of "concordctl deliverability import-report".
const (
	// EnvCoreURL is the Mail Core's base URL.
	EnvCoreURL = "CONCORD_CORE_URL"
	// EnvReportsToken is the report-ingest service token; never printed.
	EnvReportsToken = "CONCORD_REPORTS_TOKEN"
)

// MaxReportFileBytes bounds a report file (the core's limit).
const MaxReportFileBytes = 10 << 20

// minReportsTokenBytes is the shortest service token the core accepts.
const minReportsTokenBytes = 32

const importReportUsage = `Usage: concordctl deliverability import-report --recipient <address> <file>

Sends one DMARC aggregate report or SMTP TLS report (gzip, zip or plain
XML/JSON, at most 10 MiB) to the Mail Core, as the inbound report mailbox
does. The recipient is the address the report was sent to, for example
dmarc+<token>@dmarc.concord.example; it selects the format and the domain.

Environment:
  CONCORD_CORE_URL       the Mail Core, for example http://localhost:8080
  CONCORD_REPORTS_TOKEN  the report-ingest service token; never printed
  CONCORD_WORKLOAD_TOKEN_FILE  file with the operator's workload token
                         (kubectl create token concord-operator --audience
                         concord-core); needed when the core enforces
                         workload identity

Prints stored, duplicate (imported before) or dropped (the token or domain
did not match; not an error) and exits 0; exits 1 when the core refuses
the report or cannot be reached.
`

var ingestOutcomes = map[corev1.IngestOutcome]string{
	corev1.IngestOutcome_INGEST_OUTCOME_STORED:    "stored",
	corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE: "duplicate",
	corev1.IngestOutcome_INGEST_OUTCOME_DROPPED:   "dropped",
}

// runImportReport sends a report file to FeedbackIngestService.
func runImportReport(ctx context.Context, args []string, sio IO) int {
	flags := flag.NewFlagSet("import-report", flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, importReportUsage) }
	recipient := flags.String("recipient", "", "address the report was sent to (required)")
	timeout := flags.Duration("timeout", time.Minute, "timeout of the call")
	if code, ok := parseFlags(flags, args, 1, sio); !ok {
		return code
	}
	if flags.NArg() != 1 || strings.TrimSpace(*recipient) == "" {
		return usageError(sio, "import-report", "give --recipient and one report file")
	}
	base, token, err := ingestConfig(sio)
	if err != nil {
		return usageError(sio, "import-report", err.Error())
	}
	data, err := readReportFile(flags.Arg(0))
	if err != nil {
		printText(sio.Stderr, "concordctl deliverability import-report: "+err.Error()+"\n")
		return ExitError
	}
	hc := coreHTTPClient(sio)
	client := corev1connect.NewFeedbackIngestServiceClient(hc, base)
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	req := connect.NewRequest(&corev1.IngestReportRequest{Recipient: strings.TrimSpace(*recipient), Data: data})
	authn.SetBearerToken(req.Header(), token)
	resp, err := client.IngestReport(ctx, req)
	if err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl deliverability import-report: the core refused the report: %s\n", errorText(err)))
		return ExitError
	}
	outcome, ok := ingestOutcomes[resp.Msg.GetOutcome()]
	if !ok {
		printText(sio.Stderr, "concordctl deliverability import-report: the core returned no outcome\n")
		return ExitError
	}
	printText(sio.Stdout, fmt.Sprintf("%s: %s report\n", outcome, resp.Msg.GetKind()))
	return ExitOK
}

// errorText is a connect error's code and message (the core's messages
// carry no secrets).
func errorText(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code().String() + ": " + ce.Message()
	}
	return "the core cannot be reached"
}

// ingestConfig reads CONCORD_CORE_URL and CONCORD_REPORTS_TOKEN. Errors
// never contain the token.
func ingestConfig(sio IO) (base, token string, err error) {
	base, err = parseCoreURL(lookupEnv(sio, EnvCoreURL))
	if err != nil {
		return "", "", fmt.Errorf("%s %w", EnvCoreURL, err)
	}
	token = lookupEnv(sio, EnvReportsToken)
	if len(token) < minReportsTokenBytes {
		return "", "", fmt.Errorf("%s must be set (at least %d bytes)", EnvReportsToken, minReportsTokenBytes)
	}
	return base, token, nil
}

// parseCoreURL checks the Mail Core's base URL: http or https, a host, no
// credentials in it.
func parseCoreURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if raw == "" || err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("must be the Mail Core's http(s) URL")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// readReportFile reads at most MaxReportFileBytes.
func readReportFile(path string) ([]byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("report file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxReportFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("report file: %w", err)
	}
	if len(data) > MaxReportFileBytes {
		return nil, errors.New("report file: larger than 10 MiB")
	}
	if len(data) == 0 {
		return nil, errors.New("report file: empty")
	}
	return data, nil
}
