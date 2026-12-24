package feedback_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/feedback"
	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var (
	now      = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	reportAt = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	secret   = []byte("feedback-test-secret-0123456789abcdef")
	platform = netip.MustParseAddr("192.0.2.10")
)

// warnings records Warn calls.
type warnings struct {
	mu    sync.Mutex
	calls []model.ReputationSubject
	err   error
}

func (w *warnings) Warn(_ context.Context, subj model.ReputationSubject, cause model.BreakerCause, until time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cause != model.CauseDMARCFailures || !until.After(now) {
		return errors.New("unexpected warning")
	}
	w.calls = append(w.calls, subj)
	return w.err
}

type fixture struct {
	store  *memory.Store
	svc    *feedback.Service
	tokens *feedback.Tokens
	warn   *warnings
	clk    *clock.Manual
}

func newFixture(t *testing.T, cfg feedback.Config) *fixture {
	t.Helper()
	f := &fixture{store: memory.New(), warn: &warnings{}, clk: clock.NewManual(now)}
	var err error
	f.tokens, err = feedback.NewTokens(secret)
	require.NoError(t, err)
	f.svc, err = feedback.New(feedback.Deps{
		Tx: f.store, Domains: f.store, Tokens: f.tokens, IDs: idgen.New(f.clk), Clock: f.clk, Signals: f.warn,
		PlatformIPs: func() []netip.Addr { return []netip.Addr{platform} },
	}, cfg)
	require.NoError(t, err)
	return f
}

var seq atomic.Int64

// domain stores an organization with one domain named name.
func (f *fixture) domain(t *testing.T, name string) model.Domain {
	t.Helper()
	n := seq.Add(1)
	ids := idgen.New(f.clk)
	u, err := ids.NewUUID()
	require.NoError(t, err)
	org := model.Organization{ID: model.NewOrgID(u), Slug: fmt.Sprintf("org-%d", n), Name: "Org", TrustTier: model.TrustVerified, CreatedAt: now}
	require.NoError(t, f.store.CreateOrganization(t.Context(), org))
	du, err := ids.NewUUID()
	require.NoError(t, err)
	d := model.Domain{ID: model.NewDomainID(du), OrgID: org.ID, Name: name, Status: model.DomainActive, VerifyToken: "v", DKIMSelector: "s1", CreatedAt: now}
	require.NoError(t, f.store.CreateDomain(t.Context(), org.ID, d))
	return d
}

func principal(d model.Domain, scopes ...model.Scope) model.Principal {
	return model.Principal{OrgID: d.OrgID, CredentialID: "key_x", Scopes: scopes}
}

// dmarcXML is a DMARC report for domain: one record per (ip, count, pass).
func dmarcXML(domain, id string, records ...string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<feedback><report_metadata><org_name>google.com</org_name><email>noreply@google.com</email>
<report_id>` + id + `</report_id><date_range><begin>` + strconv.FormatInt(reportAt.Unix(), 10) + `</begin><end>` +
		strconv.FormatInt(reportAt.Add(24*time.Hour-time.Second).Unix(), 10) + `</end></date_range></report_metadata>
<policy_published><domain>` + domain + `</domain><p>none</p></policy_published>` + strings.Join(records, "") + `</feedback>`)
}

func record(ip string, count int, dkim, spf, from string) string {
	disp := "none"
	return fmt.Sprintf(`<record><row><source_ip>%s</source_ip><count>%d</count><policy_evaluated><disposition>%s</disposition>`+
		`<dkim>%s</dkim><spf>%s</spf></policy_evaluated></row><identifiers><header_from>%s</header_from></identifiers></record>`,
		ip, count, disp, dkim, spf, from)
}

func tlsJSON(domain, id string) []byte {
	return []byte(`{"organization-name":"Google Inc.","date-range":{"start-datetime":"2026-12-06T00:00:00Z",` +
		`"end-datetime":"2026-12-06T23:59:59Z"},"contact-info":"x@google.com","report-id":"` + id + `",` +
		`"policies":[{"policy":{"policy-type":"sts","policy-domain":"` + domain + `"},` +
		`"summary":{"total-successful-session-count":100,"total-failure-session-count":3},` +
		`"failure-details":[{"result-type":"certificate-expired","failed-session-count":2}]}]}`)
}

func gz(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestIngestDMARCAndSummarize(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	ctx := t.Context()
	domain := env.domain(t, "acme.example")
	rcpt := "dmarc+" + env.tokens.Token(domain.ID) + "@dmarc.concord.example"
	raw := gz(t, dmarcXML("acme.example", "r1",
		record("192.0.2.10", 100, "pass", "pass", "acme.example"),
		record("198.51.100.7", 10, "fail", "fail", "acme.example"),
		record("198.51.100.7", 5, "fail", "pass", "news.acme.example"),
		record("203.0.113.9", 50, "fail", "fail", "other.example"), // not this domain: ignored
	))
	res, err := env.svc.Ingest(ctx, rcpt, raw)
	require.NoError(t, err)
	assert.Equal(t, feedback.Result{Outcome: model.IngestStored, Kind: model.ReportDMARC}, res)

	// Idempotent per reporter and report ID.
	res, err = env.svc.Ingest(ctx, strings.ToUpper(rcpt[:6])+rcpt[6:], raw)
	require.NoError(t, err)
	assert.Equal(t, model.IngestDuplicate, res.Outcome)

	summary, err := env.svc.DMARCSummary(ctx, principal(domain, model.ScopeAnalyticsRead), domain.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, "acme.example", summary.DomainName)
	assert.Equal(t, int64(1), summary.Reports)
	assert.Equal(t, []string{"google.com"}, summary.Reporters)
	assert.Equal(t, int64(115), summary.Total.Messages)
	assert.Equal(t, int64(105), summary.Total.DMARCPass)
	assert.Equal(t, int64(10), summary.Total.Failed())
	assert.Equal(t, int64(105), summary.Total.SPFPass)
	assert.Equal(t, int64(100), summary.Total.DKIMPass)
	require.Len(t, summary.Days, 1)
	assert.Equal(t, reportAt, summary.Days[0].Day)
	require.Len(t, summary.Days[0].Sources, 2)
	assert.Equal(t, platform, summary.Days[0].Sources[0].Row.SourceIP)
	assert.True(t, summary.Days[0].Sources[0].Platform)
	assert.False(t, summary.Days[0].Sources[1].Platform)
	assert.Empty(t, env.warn.calls, "the platform IP passed")

	// One audit event per stored report.
	page, err := env.store.ListAudit(ctx, domain.OrgID, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "feedback_report.dmarc.ingest", page.Items[0].Action)
}

func TestIngestTLSAndSummarize(t *testing.T) {
	t.Parallel()
	f := newFixture(t, feedback.Config{})
	ctx := t.Context()
	d := f.domain(t, "acme.example")
	res, err := f.svc.Ingest(ctx, "tlsrpt+"+f.tokens.Token(d.ID)+"@concord.example", gz(t, tlsJSON("acme.example", "t1")))
	require.NoError(t, err)
	assert.Equal(t, feedback.Result{Outcome: model.IngestStored, Kind: model.ReportTLSRPT}, res)
	s, err := f.svc.TLSSummary(ctx, principal(d, model.ScopeAnalyticsRead), d.ID, 7)
	require.NoError(t, err)
	assert.Equal(t, int64(100), s.Successful)
	assert.Equal(t, int64(3), s.Failed)
	require.Len(t, s.Days, 1)
	assert.Len(t, s.Days[0].Results, 3, "success, certificate-expired, other")
	assert.Equal(t, int64(1), s.Reports)
}

func TestIngestDropsForgedOrMismatchedTokens(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	ctx := t.Context()
	victim := env.domain(t, "victim.example")
	attacker := env.domain(t, "attacker.example")
	other, err := feedback.NewTokens([]byte("another-secret-entirely-0123456789abcdef"))
	require.NoError(t, err)
	cases := map[string]struct {
		rcpt string
		raw  []byte
	}{
		// The attacker's own valid address, with a report claiming the victim's domain.
		"token of another domain":    {"dmarc+" + env.tokens.Token(attacker.ID) + "@x", dmarcXML("victim.example", "a", record("192.0.2.10", 500, "fail", "fail", "victim.example"))},
		"token under another secret": {"dmarc+" + other.Token(victim.ID) + "@x", dmarcXML("victim.example", "b", record("192.0.2.10", 1, "pass", "pass", "victim.example"))},
		"unknown domain":             {"dmarc+" + env.tokens.Token(victim.ID) + "@x", dmarcXML("nobody.example", "c", record("192.0.2.10", 1, "pass", "pass", "nobody.example"))},
		"tls for another domain":     {"tlsrpt+" + env.tokens.Token(attacker.ID) + "@x", tlsJSON("victim.example", "d")},
	}
	for name, tc := range cases {
		res, err := env.svc.Ingest(ctx, tc.rcpt, tc.raw)
		require.NoError(t, err, name)
		assert.Equal(t, model.IngestDropped, res.Outcome, name)
	}
	for _, d := range []model.Domain{victim, attacker} {
		s, err := env.svc.DMARCSummary(ctx, principal(d, model.ScopeAnalyticsRead), d.ID, 30)
		require.NoError(t, err)
		assert.Zero(t, s.Reports, d.Name)
	}
	assert.Empty(t, env.warn.calls)
}

func TestIngestRejectsInvalid(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	d := env.domain(t, "acme.example")
	tok := env.tokens.Token(d.ID)
	cases := map[string]struct {
		rcpt string
		raw  []byte
	}{
		"no prefix":      {"postmaster+" + tok + "@x", dmarcXML("acme.example", "r")},
		"short token":    {"dmarc+abc@x", dmarcXML("acme.example", "r")},
		"no host":        {"dmarc+" + tok, dmarcXML("acme.example", "r")},
		"crlf":           {"dmarc+" + tok + "@x\r\n", dmarcXML("acme.example", "r")},
		"too long":       {"dmarc+" + tok + "@" + strings.Repeat("a", 250), dmarcXML("acme.example", "r")},
		"json to dmarc":  {"dmarc+" + tok + "@x", tlsJSON("acme.example", "t")},
		"xml to tlsrpt":  {"tlsrpt+" + tok + "@x", dmarcXML("acme.example", "r")},
		"doctype":        {"dmarc+" + tok + "@x", []byte(`<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a "b">]><feedback/>`)},
		"empty":          {"dmarc+" + tok + "@x", nil},
		"wrong secrets":  {"", nil},
		"garbage binary": {"dmarc+" + tok + "@x", []byte{0x1f, 0x8b, 0, 1, 2}},
	}
	for name, tc := range cases {
		_, err := env.svc.Ingest(t.Context(), tc.rcpt, tc.raw)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestIngestDailyQuota(t *testing.T) {
	t.Parallel()
	f := newFixture(t, feedback.Config{DailyQuota: 2})
	d := f.domain(t, "acme.example")
	rcpt := "dmarc+" + f.tokens.Token(d.ID) + "@x"
	for i, want := range []model.FeedbackIngest{model.IngestStored, model.IngestStored, model.IngestDropped} {
		res, err := f.svc.Ingest(t.Context(), rcpt, dmarcXML("acme.example", fmt.Sprint("q", i), record("198.51.100.1", 1, "pass", "pass", "acme.example")))
		require.NoError(t, err)
		assert.Equal(t, want, res.Outcome, i)
	}
	f.clk.Advance(25 * time.Hour)
	res, err := f.svc.Ingest(t.Context(), rcpt, dmarcXML("acme.example", "q9", record("198.51.100.1", 1, "pass", "pass", "acme.example")))
	require.NoError(t, err)
	assert.Equal(t, model.IngestStored, res.Outcome, "the quota is per 24 hours")
}

func TestDMARCFailuresFromPlatformIPsWarn(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		records []string
		warn    bool
	}{
		"platform failing":           {[]string{record("192.0.2.10", 100, "fail", "fail", "acme.example")}, true},
		"platform at the rate":       {[]string{record("192.0.2.10", 95, "pass", "fail", "acme.example"), record("192.0.2.10", 5, "fail", "fail", "mail.acme.example")}, true},
		"platform below the rate":    {[]string{record("192.0.2.10", 96, "pass", "fail", "acme.example"), record("192.0.2.10", 4, "fail", "fail", "mail.acme.example")}, false},
		"too few platform messages":  {[]string{record("192.0.2.10", 49, "fail", "fail", "acme.example")}, false},
		"other senders failing":      {[]string{record("198.51.100.1", 1000, "fail", "fail", "acme.example")}, false},
		"platform ok others failing": {[]string{record("192.0.2.10", 100, "pass", "pass", "acme.example"), record("198.51.100.1", 900, "fail", "fail", "acme.example")}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newFixture(t, feedback.Config{})
			d := env.domain(t, "acme.example")
			res, err := env.svc.Ingest(t.Context(), "dmarc+"+env.tokens.Token(d.ID)+"@x", dmarcXML("acme.example", "w", tc.records...))
			require.NoError(t, err)
			require.Equal(t, model.IngestStored, res.Outcome)
			if !tc.warn {
				assert.Empty(t, env.warn.calls)
				return
			}
			assert.ElementsMatch(t, []model.ReputationSubject{
				model.DomainSubject(d.OrgID, d.ID, model.StreamTransactional),
				model.DomainSubject(d.OrgID, d.ID, model.StreamMarketing),
			}, env.warn.calls)
		})
	}
}

func TestWarnFailureDoesNotFailIngest(t *testing.T) {
	t.Parallel()
	f := newFixture(t, feedback.Config{})
	f.warn.err = model.ErrUnavailable
	d := f.domain(t, "acme.example")
	res, err := f.svc.Ingest(t.Context(), "dmarc+"+f.tokens.Token(d.ID)+"@x",
		dmarcXML("acme.example", "w", record("192.0.2.10", 100, "fail", "fail", "acme.example")))
	require.NoError(t, err)
	assert.Equal(t, model.IngestStored, res.Outcome)
}

func TestSummaryAuthorizationAndIsolation(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	ctx := t.Context()
	domainA := env.domain(t, "a.example")
	b := env.domain(t, "b.example")
	_, err := env.svc.Ingest(ctx, "dmarc+"+env.tokens.Token(domainA.ID)+"@x", dmarcXML("a.example", "r", record("198.51.100.1", 3, "pass", "pass", "a.example")))
	require.NoError(t, err)

	_, err = env.svc.DMARCSummary(ctx, principal(b, model.ScopeAnalyticsRead), domainA.ID, 30)
	require.ErrorIs(t, err, model.ErrNotFound, "B cannot read A's domain")
	_, err = env.svc.TLSSummary(ctx, principal(b, model.ScopeAnalyticsRead), domainA.ID, 30)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.DMARCSummary(ctx, principal(domainA, model.ScopeSendTx), domainA.ID, 30)
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = env.svc.TLSSummary(ctx, model.Principal{}, domainA.ID, 30)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	for _, days := range []int{-1, 401} {
		_, err = env.svc.DMARCSummary(ctx, principal(domainA, model.ScopeAnalyticsRead), domainA.ID, days)
		require.ErrorIs(t, err, model.ErrInvalid)
	}
	_, err = env.svc.DMARCSummary(ctx, principal(domainA, model.ScopeAnalyticsRead), "dom_bad", 30)
	require.ErrorIs(t, err, model.ErrInvalid)

	// The period excludes older days.
	env.clk.Advance(10 * 24 * time.Hour)
	s, err := env.svc.DMARCSummary(ctx, principal(domainA, model.ScopeAnalyticsRead), domainA.ID, 7)
	require.NoError(t, err)
	assert.Empty(t, s.Days)
	assert.Zero(t, s.Reports)
}

func TestIngestWithoutTokens(t *testing.T) {
	t.Parallel()
	st := memory.New()
	clk := clock.NewManual(now)
	svc, err := feedback.New(feedback.Deps{Tx: st, Domains: st, IDs: idgen.New(clk), Clock: clk}, feedback.Config{})
	require.NoError(t, err)
	_, err = svc.Ingest(t.Context(), "dmarc+x@y", nil)
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestNewValidates(t *testing.T) {
	t.Parallel()
	st := memory.New()
	clk := clock.NewManual(now)
	_, err := feedback.New(feedback.Deps{Tx: st}, feedback.Config{})
	require.Error(t, err)
	_, err = feedback.New(feedback.Deps{Tx: st, Domains: st, IDs: idgen.New(clk), Clock: clk}, feedback.Config{FailureRate: 2})
	require.Error(t, err)
}

// failingStore fails the purge.
type failingStore struct{ ports.FeedbackStore }

func (failingStore) PurgeFeedbackReports(context.Context, time.Time, int) (int, error) {
	return 0, model.ErrUnavailable
}

func TestPurger(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	ctx := t.Context()
	d := env.domain(t, "acme.example")
	_, err := env.svc.Ingest(ctx, "dmarc+"+env.tokens.Token(d.ID)+"@x", dmarcXML("acme.example", "old", record("198.51.100.1", 1, "pass", "pass", "acme.example")))
	require.NoError(t, err)
	p, err := feedback.NewPurger(env.store, env.clk, nil, 0, 1)
	require.NoError(t, err)
	n, err := p.RunOnce(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "inside the 13 months")

	env.clk.Advance(model.ReportRetention + 48*time.Hour)
	assert.Equal(t, model.Day(env.clk.Now().Add(-model.ReportRetention)), feedback.Cutoff(env.clk.Now()))
	n, err = p.RunOnce(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	_, err = feedback.NewPurger(nil, env.clk, nil, 0, 0)
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = feedback.NewPurger(env.store, env.clk, nil, time.Millisecond, 0)
	require.ErrorIs(t, err, model.ErrInvalid)

	bad, err := feedback.NewPurger(failingStore{}, env.clk, nil, time.Second, 0)
	require.NoError(t, err)
	_, err = bad.RunOnce(ctx)
	require.ErrorIs(t, err, model.ErrUnavailable)

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.NoError(t, bad.Run(cctx))
}

// brokenDomains fails every lookup.
type brokenDomains struct{ ports.DomainStore }

func (brokenDomains) LookupDomainByName(context.Context, string) (model.Domain, error) {
	return model.Domain{}, model.ErrUnavailable
}

// brokenTx fails every transaction.
type brokenTx struct{}

func (brokenTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return model.ErrUnavailable
}

func TestIngestStoreErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t, feedback.Config{})
	d := f.domain(t, "acme.example")
	rcpt := "dmarc+" + f.tokens.Token(d.ID) + "@x"
	raw := dmarcXML("acme.example", "e", record("198.51.100.1", 1, "pass", "pass", "acme.example"))
	for name, deps := range map[string]feedback.Deps{
		"domain lookup": {Tx: f.store, Domains: brokenDomains{}},
		"transaction":   {Tx: brokenTx{}, Domains: f.store},
	} {
		deps.Tokens, deps.IDs, deps.Clock = f.tokens, idgen.New(f.clk), f.clk
		svc, err := feedback.New(deps, feedback.Config{})
		require.NoError(t, err)
		_, err = svc.Ingest(t.Context(), rcpt, raw)
		require.ErrorIs(t, err, model.ErrUnavailable, name)
	}
}

func TestIngestWithoutPlatformIPsNeverWarns(t *testing.T) {
	t.Parallel()
	st := memory.New()
	clk := clock.NewManual(now)
	tokens, err := feedback.NewTokens(secret)
	require.NoError(t, err)
	w := &warnings{}
	svc, err := feedback.New(feedback.Deps{Tx: st, Domains: st, Tokens: tokens, IDs: idgen.New(clk), Clock: clk, Signals: w}, feedback.Config{})
	require.NoError(t, err)
	f := &fixture{store: st, clk: clk}
	d := f.domain(t, "acme.example")
	res, err := svc.Ingest(t.Context(), "dmarc+"+tokens.Token(d.ID)+"@x",
		dmarcXML("acme.example", "n", record("192.0.2.10", 1000, "fail", "fail", "acme.example")))
	require.NoError(t, err)
	assert.Equal(t, model.IngestStored, res.Outcome)
	assert.Empty(t, w.calls)
}

func TestIngestTLSManyPolicyDomains(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	domain := env.domain(t, "acme.example")
	policies := make([]string, 0, 10)
	for i := range 9 {
		policies = append(policies, fmt.Sprintf(`{"policy":{"policy-type":"sts","policy-domain":"d%d.example"},`+
			`"summary":{"total-successful-session-count":1,"total-failure-session-count":0}}`, i))
	}
	policies = append(policies, `{"policy":{"policy-type":"sts","policy-domain":"acme.example"},`+
		`"summary":{"total-successful-session-count":1,"total-failure-session-count":0}}`)
	doc := `{"organization-name":"Google Inc.","date-range":{"start-datetime":"2026-12-06T00:00:00Z",` +
		`"end-datetime":"2026-12-06T23:59:59Z"},"contact-info":"x@google.com","report-id":"many",` +
		`"policies":[` + strings.Join(policies, ",") + `]}`
	res, err := env.svc.Ingest(t.Context(), "tlsrpt+"+env.tokens.Token(domain.ID)+"@x", []byte(doc))
	require.NoError(t, err)
	assert.Equal(t, model.IngestDropped, res.Outcome, "only the first eight domains are candidates")
}

func TestPurgerRun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, feedback.Config{})
		d := f.domain(t, "acme.example")
		_, err := f.svc.Ingest(t.Context(), "dmarc+"+f.tokens.Token(d.ID)+"@x",
			dmarcXML("acme.example", "r", record("198.51.100.1", 1, "pass", "pass", "acme.example")))
		require.NoError(t, err)
		f.clk.Advance(model.ReportRetention + 48*time.Hour)
		purger, err := feedback.NewPurger(f.store, f.clk, nil, time.Hour, 0)
		require.NoError(t, err)
		bad, err := feedback.NewPurger(failingStore{}, f.clk, nil, time.Hour, 0)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 2)
		go func() { done <- purger.Run(ctx) }()
		go func() { done <- bad.Run(ctx) }()
		time.Sleep(90 * time.Minute)
		synctest.Wait()
		cancel()
		require.NoError(t, <-done)
		require.NoError(t, <-done)
		n, err := purger.RunOnce(t.Context())
		require.NoError(t, err)
		assert.Zero(t, n, "the loop purged it")
	})
}

// failingFeedback fails the one FeedbackStore read named by fail.
type failingFeedback struct {
	ports.FeedbackStore
	fail string
}

func (f failingFeedback) FeedbackStats(ctx context.Context, org model.OrgID, kind model.ReportKind, q model.FeedbackQuery, n int) (int64, []string, error) {
	if f.fail == "stats" {
		return 0, nil, model.ErrUnavailable
	}
	return f.FeedbackStore.FeedbackStats(ctx, org, kind, q, n)
}

func (f failingFeedback) DMARCDays(ctx context.Context, org model.OrgID, q model.FeedbackQuery) ([]model.DMARCRow, error) {
	if f.fail == "days" {
		return nil, model.ErrUnavailable
	}
	return f.FeedbackStore.DMARCDays(ctx, org, q)
}

func (f failingFeedback) DMARCSources(ctx context.Context, org model.OrgID, q model.FeedbackQuery, perDay int) ([]model.DMARCRow, error) {
	if f.fail == "sources" {
		return nil, model.ErrUnavailable
	}
	return f.FeedbackStore.DMARCSources(ctx, org, q, perDay)
}

func (f failingFeedback) TLSResults(ctx context.Context, org model.OrgID, q model.FeedbackQuery) ([]model.TLSRow, error) {
	if f.fail == "tls" {
		return nil, model.ErrUnavailable
	}
	return f.FeedbackStore.TLSResults(ctx, org, q)
}

// failingReads runs tenant transactions on the memory store with one
// feedback read failing.
type failingReads struct {
	st   *memory.Store
	fail string
}

func (f failingReads) InTenantTx(ctx context.Context, org model.OrgID, fn func(context.Context, ports.Stores) error) error {
	return f.st.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		tx.Feedback = failingFeedback{FeedbackStore: tx.Feedback, fail: f.fail}
		return fn(ctx, tx)
	})
}

// TestSummaryStoreErrors: a failing read fails the summary with the
// store's error (retryable) instead of returning a partial summary.
func TestSummaryStoreErrors(t *testing.T) {
	t.Parallel()
	env := newFixture(t, feedback.Config{})
	domain := env.domain(t, "acme.example")
	reader := principal(domain, model.ScopeAnalyticsRead)
	for _, fail := range []string{"stats", "days", "sources", "tls"} {
		svc, err := feedback.New(feedback.Deps{
			Tx: failingReads{st: env.store, fail: fail}, Domains: env.store, Tokens: env.tokens, IDs: idgen.New(env.clk), Clock: env.clk,
		}, feedback.Config{})
		require.NoError(t, err)
		if fail == "tls" || fail == "stats" {
			s, err := svc.TLSSummary(t.Context(), reader, domain.ID, 7)
			require.ErrorIs(t, err, model.ErrUnavailable, fail)
			assert.Empty(t, s.DomainName, "no partial summary")
		}
		if fail != "tls" {
			s, err := svc.DMARCSummary(t.Context(), reader, domain.ID, 7)
			require.ErrorIs(t, err, model.ErrUnavailable, fail)
			assert.Empty(t, s.DomainName, "no partial summary")
		}
	}
	// An unknown domain of the caller's own organization.
	_, err := env.svc.TLSSummary(t.Context(), reader, "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2Z", 7)
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = env.svc.TLSSummary(t.Context(), reader, domain.ID, 401)
	require.ErrorIs(t, err, model.ErrInvalid)
}
