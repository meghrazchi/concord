package app_test

import (
	"io"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/service"
)

const (
	testReportSecret = "test-report-token-secret-aaaaaaaaaaaaaaaaaaaaaa"
	testReportsToken = "reports-service-token-0123456789abcdef"
)

func feedbackConfig() app.Config {
	cfg := memoryConfig()
	cfg.ReportTokenSecrets = testReportSecret
	cfg.ReportsToken = testReportsToken
	cfg.FeedbackPurge = true
	return cfg
}

var ruaToken = regexp.MustCompile(`mailto:(dmarc\+[a-z2-7]{24}@[^;,\s]+)`)

// TestFeedbackEndToEnd: the DNS plan of the seed domain names its own
// report address; a report sent to it through FeedbackIngestService with
// the reports token is stored once and summarized for the tenant, and the
// reports token opens no tenant service.
func TestFeedbackEndToEnd(t *testing.T) {
	t.Parallel()
	cfg := feedbackConfig()
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Feedback)
	require.NotNil(t, core.FeedbackPurger)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	ctx := t.Context()

	domains := corev1connect.NewDomainServiceClient(srv.Client(), srv.URL)
	list, err := domains.ListDomains(ctx, bearer(&corev1.ListDomainsRequest{}))
	require.NoError(t, err)
	require.NotEmpty(t, list.Msg.GetDomains())
	dom := list.Msg.GetDomains()[0]
	plan, err := domains.GetDNSPlan(ctx, bearer(&corev1.GetDNSPlanRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	var rcpt string
	for _, r := range plan.Msg.GetRecords() {
		if m := ruaToken.FindStringSubmatch(r.GetValue()); m != nil {
			rcpt = m[1]
		}
	}
	require.NotEmpty(t, rcpt, "the DMARC record names the domain's own report address")

	now := time.Now().UTC().Truncate(24 * time.Hour).Add(-24 * time.Hour)
	xml := `<?xml version="1.0"?><feedback><report_metadata><org_name>google.com</org_name><email>noreply@google.com</email>` +
		`<report_id>e2e-1</report_id><date_range><begin>` + strconv.FormatInt(now.Unix(), 10) + `</begin><end>` + strconv.FormatInt(now.Add(24*time.Hour-time.Second).Unix(), 10) +
		`</end></date_range></report_metadata><policy_published><domain>` + dom.GetName() + `</domain><p>none</p></policy_published>` +
		`<record><row><source_ip>198.51.100.7</source_ip><count>12</count><policy_evaluated><disposition>none</disposition>` +
		`<dkim>pass</dkim><spf>fail</spf></policy_evaluated></row><identifiers><header_from>` + dom.GetName() + `</header_from></identifiers></record></feedback>`

	ingest := corev1connect.NewFeedbackIngestServiceClient(srv.Client(), srv.URL)
	send := func(token string) (*connect.Response[corev1.IngestReportResponse], error) {
		req := connect.NewRequest(&corev1.IngestReportRequest{Recipient: rcpt, Data: []byte(xml)})
		req.Header().Set("Authorization", "Bearer "+token)
		return ingest.IngestReport(ctx, req)
	}
	_, err = send(seedKey)
	require.Error(t, err, "a tenant key cannot ingest reports")
	res, err := send(testReportsToken)
	require.NoError(t, err)
	assert.Equal(t, corev1.IngestOutcome_INGEST_OUTCOME_STORED, res.Msg.GetOutcome())
	res, err = send(testReportsToken)
	require.NoError(t, err)
	assert.Equal(t, corev1.IngestOutcome_INGEST_OUTCOME_DUPLICATE, res.Msg.GetOutcome())

	fb := corev1connect.NewFeedbackServiceClient(srv.Client(), srv.URL)
	sum, err := fb.GetDMARCSummary(ctx, bearer(&corev1.GetDMARCSummaryRequest{DomainId: dom.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.Msg.GetReports())
	assert.Equal(t, int64(12), sum.Msg.GetTotal().GetMessages())
	assert.Equal(t, int64(12), sum.Msg.GetTotal().GetDmarcPass())
	req := bearer(&corev1.GetTLSReportSummaryRequest{DomainId: dom.GetId()})
	req.Header().Set("Authorization", "Bearer "+testReportsToken)
	_, err = fb.GetTLSReportSummary(ctx, req)
	require.Error(t, err, "the reports token opens no tenant service")
}

func TestFeedbackWithoutSecrets(t *testing.T) {
	t.Parallel()
	core, _ := wired(t, memoryConfig())
	require.NotNil(t, core.Feedback, "the summaries are always served")
	assert.Nil(t, core.Watchdog, "no blocklists configured")
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	ingest := corev1connect.NewFeedbackIngestServiceClient(srv.Client(), srv.URL)
	req := connect.NewRequest(&corev1.IngestReportRequest{Recipient: "dmarc+x@y"})
	req.Header().Set("Authorization", "Bearer "+testReportsToken)
	_, err := ingest.IngestReport(t.Context(), req)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "the ingest service is not mounted")
}

func TestWatchdogWired(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DNSBLZones = "barracuda,spamcop"
	cfg.DNSBLInterval = time.Hour
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Watchdog)
}

func TestFeedbackConfigValidation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mod  func(*app.Config)
		want string
	}{
		"short secret":         {func(c *app.Config) { c.ReportTokenSecrets = "short" }, "CONCORD_REPORT_TOKEN_SECRETS"},
		"short reports token":  {func(c *app.Config) { c.ReportsToken = "short" }, "CONCORD_REPORTS_TOKEN"},
		"shared reports token": {func(c *app.Config) { c.WorkerToken = c.ReportsToken }, "CONCORD_REPORTS_TOKEN"},
		"token without secret": {func(c *app.Config) { c.ReportTokenSecrets = "" }, "CONCORD_REPORTS_TOKEN"},
		"negative quota":       {func(c *app.Config) { c.FeedbackDailyQuota = -1 }, "CONCORD_FEEDBACK_DAILY_QUOTA"},
		"unknown zone":         {func(c *app.Config) { c.DNSBLZones = "spamhaus,not a zone" }, "CONCORD_DNSBL_ZONES"},
		"bad dqs key":          {func(c *app.Config) { c.DNSBLZones, c.SpamhausDQSKey = "spamhaus", "a.b" }, "CONCORD_DNSBL_ZONES"},
		"short interval":       {func(c *app.Config) { c.DNSBLInterval = time.Second }, "CONCORD_DNSBL_INTERVAL"},
	} {
		cfg := feedbackConfig()
		cfg.TransportDriver = "smtp"
		tc.mod(&cfg)
		err := cfg.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.NotContains(t, err.Error(), testReportSecret, name)
		assert.NotContains(t, err.Error(), testReportsToken, name)
	}
	cfg := feedbackConfig()
	cfg.TransportDriver = "smtp"
	cfg.DNSBLZones, cfg.SpamhausDQSKey = "spamhaus,barracuda", "dqskey123"
	require.NoError(t, cfg.Validate())
}

func TestBlocklistCommands(t *testing.T) {
	t.Parallel()
	env := map[string]string{"CONCORD_DNSBL_ZONES": "barracuda"}
	for name, args := range map[string][]string{
		"blocklist args":   {"egress", "blocklist", "x"},
		"release no ip":    {"egress", "release"},
		"release bad ip":   {"egress", "release", "-ip", "nope"},
		"release extra":    {"egress", "release", "-ip", "192.0.2.1", "x"},
		"release bad flag": {"egress", "release", "-nope"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			code, _, _ := runCmd(t, env, args...)
			assert.Equal(t, 2, code)
		})
	}
	code, _, errOut := runCmd(t, nil, "egress", "blocklist")
	assert.Equal(t, 2, code)
	assert.Contains(t, errOut, "CONCORD_DNSBL_ZONES is required")

	// An empty inventory: nothing to look up, so no network.
	code, out, errOut := runCmd(t, env, "egress", "blocklist")
	require.Equal(t, 0, code, errOut)
	assert.Contains(t, out, "checked 0 IPs: 0 listings, 0 failed lookups")
	code, _, errOut = runCmd(t, env, "egress", "release", "-ip", "192.0.2.1")
	assert.Equal(t, service.ExitRuntime, code)
	assert.Contains(t, errOut, "not found")
}
