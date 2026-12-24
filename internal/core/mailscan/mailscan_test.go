package mailscan_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/mailscan"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratelimitmemory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// eicarTestString is the standard antivirus test file; it is harmless.
const eicarTestString = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

const eicarSignature = "Eicar-Test-Signature"

var epoch = time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

// fakeScanner is a ports.Scanner that reads the whole message (as the real
// ones do), reports the EICAR test string as infected, and can fail.
type fakeScanner struct {
	err   error
	calls int
}

func (f *fakeScanner) Scan(_ context.Context, r io.Reader) (ports.ScanResult, error) {
	f.calls++
	content, err := io.ReadAll(r)
	if err != nil {
		return ports.ScanResult{}, fmt.Errorf("fake scanner: reading content: %w", err)
	}
	if f.err != nil {
		return ports.ScanResult{}, f.err
	}
	if bytes.Contains(content, []byte(eicarTestString)) {
		return ports.ScanResult{Signature: eicarSignature}, nil
	}
	return ports.ScanResult{Clean: true}, nil
}

type fixture struct {
	svc     *mailscan.Service
	scanner *fakeScanner
	stores  ports.Stores
	org     model.OrgID
	metrics *sdkmetric.ManualReader
}

type fixtureOptions struct {
	config  mailscan.Config
	limiter ports.RateLimiter
	tx      ports.Transactor
}

func newFixture(t *testing.T, opts fixtureOptions) fixture {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(epoch)
	ids := idgen.New(clk)
	uuid, err := ids.NewUUID()
	require.NoError(t, err)
	org := model.NewOrgID(uuid)
	require.NoError(t, store.Stores().Organizations.CreateOrganization(t.Context(), model.Organization{
		ID: org, Slug: "acme", Name: "Acme", TrustTier: model.TrustVerified, CreatedAt: epoch,
	}))
	if opts.config.MaxMessageBytes == 0 {
		opts.config.MaxMessageBytes = 1024
	}
	if opts.limiter == nil {
		opts.limiter = ratelimitmemory.New(clk)
	}
	if opts.tx == nil {
		opts.tx = store
	}
	reader := sdkmetric.NewManualReader()
	scanner := &fakeScanner{}
	svc, err := mailscan.New(mailscan.Deps{
		Scanner: scanner, Limiter: opts.limiter, Tx: opts.tx, Audit: audit.NewRecorder(ids, clk),
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test"),
	}, opts.config)
	require.NoError(t, err)
	return fixture{svc: svc, scanner: scanner, stores: store.Stores(), org: org, metrics: reader}
}

func (f fixture) mailbox() model.Principal {
	return model.Principal{
		OrgID: f.org, Kind: model.CredentialMailbox, DeviceCredentialID: "apw_1", MailboxID: "mbx_1", MailboxAddress: "ana@acme.example",
	}
}

// outcomes returns concord_mail_scan_total by outcome.
func (f fixture) outcomes(t *testing.T) map[string]int64 {
	t.Helper()
	var collected metricdata.ResourceMetrics
	require.NoError(t, f.metrics.Collect(t.Context(), &collected))
	counts := map[string]int64{}
	for _, scope := range collected.ScopeMetrics {
		for _, metric := range scope.Metrics {
			if metric.Name != "concord_mail_scan_total" {
				continue
			}
			sum, ok := metric.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, point := range sum.DataPoints {
				outcome, _ := point.Attributes.Value("outcome")
				counts[outcome.AsString()] += point.Value
			}
		}
	}
	return counts
}

func TestScanMessageVerdicts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		body       string
		scannerErr error
		want       mailscan.Result
		outcome    string
	}{
		{"clean", "Subject: hi\r\n\r\nhello", nil, mailscan.Result{Verdict: mailscan.VerdictClean}, "clean"},
		{
			"infected", "Subject: x\r\n\r\n" + eicarTestString, nil,
			mailscan.Result{Verdict: mailscan.VerdictInfected, Signature: eicarSignature},
			"infected",
		},
		{
			"scanner unreachable", "Subject: hi\r\n\r\nhello", fmt.Errorf("clamd dial: %w", model.ErrUnavailable),
			mailscan.Result{Verdict: mailscan.VerdictUnavailable},
			"unavailable",
		},
		{
			"scanner gives a garbled answer", "Subject: hi\r\n\r\nhello", errors.New("unexpected reply"),
			mailscan.Result{Verdict: mailscan.VerdictUnavailable},
			"unavailable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t, fixtureOptions{})
			fix.scanner.err = test.scannerErr

			got, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(test.body))

			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, map[string]int64{test.outcome: 1}, fix.outcomes(t))
		})
	}
}

func TestScanMessageNeverReportsCleanWhenTheScannerFails(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})
	fix.scanner.err = errors.New("anything at all")

	got, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))

	require.NoError(t, err)
	assert.NotEqual(t, mailscan.VerdictClean, got.Verdict)
}

func TestScanMessageEnforcesTheSizeCap(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{config: mailscan.Config{MaxMessageBytes: 100}})

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(strings.Repeat("x", 100)))
	require.NoError(t, err, "a message of exactly the cap is scanned")

	_, err = fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(strings.Repeat("x", 101)))

	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.MessageTooLarge, rejection.Reason)
	assert.Equal(t, "100", rejection.Metadata["limit_bytes"])
	assert.Equal(t, map[string]int64{"clean": 1, "too_large": 1}, fix.outcomes(t))
}

func TestScanMessageStopsReadingAtTheCap(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{config: mailscan.Config{MaxMessageBytes: 10}})
	source := &countingReader{remaining: 1 << 30}

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), source)

	require.Error(t, err)
	assert.Less(t, source.read, int64(1<<20), "the core does not drain a huge upload")
}

type countingReader struct {
	remaining, read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	if c.remaining == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), c.remaining)
	c.remaining -= n
	c.read += n
	return int(n), nil
}

func TestScanMessageRefusesAnEmptyMessage(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(""))

	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Equal(t, map[string]int64{"invalid": 1}, fix.outcomes(t))
}

func TestScanMessageReturnsABrokenStreamAsAnError(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})
	broken := io.MultiReader(strings.NewReader("partial"), errReader{model.Invalid("chunk", "frame too large")})

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), broken)

	require.ErrorIs(t, err, model.ErrInvalid, "the caller's mistake is not reported as a scanner failure")
	assert.Empty(t, fix.outcomes(t))
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestScanMessageOnlyServesMailboxAppPasswords(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})
	tests := map[string]model.Principal{
		"live key":          {OrgID: fix.org, Kind: model.CredentialLive, CredentialID: "key_1", Scopes: model.AllScopes()},
		"smtp key":          {OrgID: fix.org, Kind: model.CredentialSMTP, CredentialID: "key_2", Scopes: model.AllScopes()},
		"mailbox no id":     {OrgID: fix.org, Kind: model.CredentialMailbox},
		"mailbox no org":    {Kind: model.CredentialMailbox, MailboxID: "mbx_1"},
		"nothing at all":    {},
		"mcp token":         {OrgID: fix.org, Kind: model.CredentialMCP, CredentialID: "key_3", Scopes: model.AllScopes()},
		"mailbox with keys": {OrgID: fix.org, Kind: model.CredentialLive, MailboxID: "mbx_1", Scopes: model.AllScopes()},
	}
	for name, principal := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := fix.svc.ScanMessage(t.Context(), principal, strings.NewReader("hello"))
			require.ErrorIs(t, err, model.ErrPermissionDenied)
		})
	}
	assert.Zero(t, fix.scanner.calls, "nothing reaches the scanner")
}

func TestScanMessageRateLimitsPerMailbox(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{config: mailscan.Config{MailboxPerMinute: 2, OrgPerMinute: 100}})
	other := fix.mailbox()
	other.MailboxID = "mbx_2"

	for range 2 {
		_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))
		require.NoError(t, err)
	}
	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))

	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.RateLimited, rejection.Reason)
	assert.NotEmpty(t, rejection.Metadata["retry_after"])
	_, err = fix.svc.ScanMessage(t.Context(), other, strings.NewReader("hello"))
	require.NoError(t, err, "another mailbox has its own budget")
	assert.Equal(t, int64(1), fix.outcomes(t)["rate_limited"])
}

func TestScanMessageRateLimitsPerOrganization(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{config: mailscan.Config{MailboxPerMinute: 100, OrgPerMinute: 2}})
	other := fix.mailbox()
	other.MailboxID = "mbx_2"

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))
	require.NoError(t, err)
	_, err = fix.svc.ScanMessage(t.Context(), other, strings.NewReader("hello"))
	require.NoError(t, err)
	_, err = fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))

	var rejection *model.RejectionError
	require.ErrorAs(t, err, &rejection)
	assert.Equal(t, reason.RateLimited, rejection.Reason)
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, fmt.Errorf("valkey down: %w", model.ErrUnavailable)
}

func TestScanMessageFailsClosedWhenTheLimiterIsDown(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{limiter: failingLimiter{}})

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))

	require.ErrorIs(t, err, model.ErrUnavailable)
	assert.Zero(t, fix.scanner.calls)
}

func TestScanMessageAuditsInfectedFindingsWithoutContent(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))
	require.NoError(t, err)
	page, err := fix.stores.Audit.ListAudit(t.Context(), fix.org, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items, "a clean scan writes no audit row; it is only counted")

	_, err = fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(eicarTestString))
	require.NoError(t, err)
	page, err = fix.stores.Audit.ListAudit(t.Context(), fix.org, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	event := page.Items[0]
	assert.Equal(t, mailscan.ActionInfectedFound, event.Action)
	assert.Equal(t, "apw_1", event.ActorID)
	assert.Equal(t, string(reason.MalwareDetected), event.ResultReason)
	assert.NotContains(t, fmt.Sprintf("%+v", event), eicarTestString)
}

type failingTx struct{ ports.Transactor }

func (failingTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return fmt.Errorf("db down: %w", model.ErrUnavailable)
}

func TestScanMessageKeepsTheInfectedVerdictWhenTheAuditFails(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{tx: failingTx{}})

	got, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader(eicarTestString))

	require.NoError(t, err)
	assert.Equal(t, mailscan.VerdictInfected, got.Verdict)
}

func TestScanMessagePassesACancelledContextThrough(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, fixtureOptions{})
	fix.scanner.err = context.Canceled

	_, err := fix.svc.ScanMessage(t.Context(), fix.mailbox(), strings.NewReader("hello"))

	require.ErrorIs(t, err, context.Canceled, "a canceled request is not an unavailable scanner")
}

func TestNewValidatesItsDependencies(t *testing.T) {
	t.Parallel()
	store := memory.New()
	clk := clock.NewManual(epoch)
	valid := mailscan.Deps{
		Scanner: &fakeScanner{}, Limiter: ratelimitmemory.New(clk), Tx: store, Audit: audit.NewRecorder(idgen.New(clk), clk),
	}
	_, err := mailscan.New(valid, mailscan.Config{MaxMessageBytes: 1})
	require.NoError(t, err)
	_, err = mailscan.New(valid, mailscan.Config{})
	require.Error(t, err, "a size cap is required")
	for name, change := range map[string]func(*mailscan.Deps){
		"scanner": func(d *mailscan.Deps) { d.Scanner = nil },
		"limiter": func(d *mailscan.Deps) { d.Limiter = nil },
		"tx":      func(d *mailscan.Deps) { d.Tx = nil },
		"audit":   func(d *mailscan.Deps) { d.Audit = nil },
	} {
		deps := valid
		change(&deps)
		_, err := mailscan.New(deps, mailscan.Config{MaxMessageBytes: 1})
		require.Error(t, err, name)
	}
}
