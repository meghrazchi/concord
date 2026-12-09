package policy_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	ratememory "github.com/meghrazchi/concord/internal/core/ratelimit/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

var (
	errBoom  = errors.New("backend down")
	fixedNow = time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
)

const (
	orgID  model.OrgID        = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	domID  model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	dom2ID model.DomainID     = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2W"
	credID model.CredentialID = "key_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
)

type fakeOrgs struct {
	org model.Organization
	err error
}

func (f *fakeOrgs) GetOrganization(_ context.Context, id model.OrgID) (model.Organization, error) {
	if f.err != nil {
		return model.Organization{}, f.err
	}
	if id != f.org.ID {
		return model.Organization{}, model.ErrNotFound
	}
	return f.org, nil
}

type fakeDomains struct {
	byID      map[model.DomainID]model.Domain
	checks    map[model.DomainID][]model.DNSCheck
	getErr    error
	byNameErr error
	checksErr error
}

func (f *fakeDomains) ListDNSChecks(_ context.Context, org model.OrgID, id model.DomainID) ([]model.DNSCheck, error) {
	if f.checksErr != nil {
		return nil, f.checksErr
	}
	if d, ok := f.byID[id]; !ok || d.OrgID != org {
		return nil, model.ErrNotFound
	}
	return f.checks[id], nil
}

func (f *fakeDomains) GetDomain(_ context.Context, org model.OrgID, id model.DomainID) (model.Domain, error) {
	if f.getErr != nil {
		return model.Domain{}, f.getErr
	}
	d, ok := f.byID[id]
	if !ok || d.OrgID != org {
		return model.Domain{}, model.ErrNotFound
	}
	return d, nil
}

func (f *fakeDomains) GetDomainByName(_ context.Context, org model.OrgID, name string) (model.Domain, error) {
	if f.byNameErr != nil {
		return model.Domain{}, f.byNameErr
	}
	for id := range f.byID {
		if d := f.byID[id]; d.Name == name && d.OrgID == org {
			return d, nil
		}
	}
	return model.Domain{}, model.ErrNotFound
}

type fakeSuppressions struct {
	list map[string]bool
	err  error
	seen []string
}

func (f *fakeSuppressions) FindSuppressions(_ context.Context, _ model.OrgID, emails []string, _ model.Stream) (map[string]model.Suppression, error) {
	f.seen = append(f.seen, emails...)
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]model.Suppression{}
	for _, email := range emails {
		if f.list[email] {
			out[email] = model.Suppression{Email: email, Reason: model.SuppressHardBounce}
		}
	}
	return out, nil
}

type errLimiter struct{}

func (errLimiter) Allow(context.Context, string, ports.RateLimit, int) (ports.RateDecision, error) {
	return ports.RateDecision{}, errBoom
}

type fakeScanner struct {
	res   ports.ScanResult
	err   error
	calls int
	got   string
}

func (f *fakeScanner) Scan(_ context.Context, r io.Reader) (ports.ScanResult, error) {
	f.calls++
	b, _ := io.ReadAll(r)
	f.got = string(b)
	return f.res, f.err
}

type env struct {
	orgs    *fakeOrgs
	domains *fakeDomains
	sups    *fakeSuppressions
	limiter ports.RateLimiter
	scanner *fakeScanner
	rep     *fakeReputation
	warmup  *fakeWarmup
	clock   *clock.Manual
	cfg     policy.Config
}

func newEnv() *env {
	clk := clock.NewManual(fixedNow)
	return &env{
		orgs: &fakeOrgs{org: model.Organization{ID: orgID, TrustTier: model.TrustVerified, DailySendQuota: 1000}},
		domains: &fakeDomains{byID: map[model.DomainID]model.Domain{
			domID:  {ID: domID, OrgID: orgID, Name: "acme.com", Status: model.DomainActive},
			dom2ID: {ID: dom2ID, OrgID: orgID, Name: "pending.io", Status: model.DomainPending},
		}},
		sups:    &fakeSuppressions{list: map[string]bool{}},
		limiter: ratememory.New(clk),
		scanner: &fakeScanner{res: ports.ScanResult{Clean: true}},
		rep:     &fakeReputation{breakers: map[string]model.Breaker{}},
		warmup:  &fakeWarmup{},
		clock:   clk,
	}
}

func (e *env) engine(t *testing.T) *policy.Engine {
	t.Helper()
	en, err := policy.New(e.deps(), e.cfg, e.clock)
	require.NoError(t, err)
	return en
}

func (e *env) deps() policy.Deps {
	return policy.Deps{
		Organizations: e.orgs, Domains: e.domains, Suppressions: e.sups, Limiter: e.limiter, Scanner: e.scanner,
		Reputation: e.rep, Warmup: e.warmup,
	}
}

func principal() model.Principal {
	return model.Principal{
		OrgID: orgID, CredentialID: credID, Kind: model.CredentialLive,
		Scopes: []model.Scope{model.ScopeSendTx, model.ScopeSendMkt},
	}
}

func input() policy.Input {
	return policy.Input{
		Principal: principal(), Stream: model.StreamTransactional, From: "billing@acme.com",
		Recipients: []string{"ana@example.org", "bob@example.net"}, Content: []byte("MIME"),
	}
}

func requireReason(t *testing.T, err error, want reason.Reason) *model.RejectionError {
	t.Helper()
	var rej *model.RejectionError
	require.ErrorAs(t, err, &rej)
	assert.Equal(t, want, rej.Reason)
	return rej
}

func TestNewRequiresDeps(t *testing.T) {
	t.Parallel()
	_, err := policy.New(policy.Deps{}, policy.Config{}, clock.NewManual(fixedNow))
	require.Error(t, err)
}

func TestGateOrder(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []string{
		"binding", "domain", "alignment", "scope", "compliance", "suppression",
		"trust_tier", "breaker", "content_lint", "scan", "spam_score", "mcp_budget", "breaker_probe", "probation", "hourly_rate", "daily_quota",
		"anomaly", "warmup",
	}, newEnv().engine(t).Gates())
}

func TestAccepts(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	decision, err := fixture.engine(t).Evaluate(t.Context(), input())
	require.NoError(t, err)
	assert.Equal(t, domID, decision.Domain.ID)
	assert.Equal(t, orgID, decision.Organization.ID)
	assert.Equal(t, 2, decision.AcceptedCount())
	assert.True(t, decision.Recipients[0].Accepted())
	assert.Equal(t, 1, fixture.scanner.calls)
	assert.Equal(t, "MIME", fixture.scanner.got)
}

func TestInvalidInput(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*policy.Input){
		"no org":        func(in *policy.Input) { in.Principal.OrgID = "" },
		"bad stream":    func(in *policy.Input) { in.Stream = model.StreamAll },
		"no sender":     func(in *policy.Input) { in.From = "" },
		"no recipients": func(in *policy.Input) { in.Recipients = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := input()
			mutate(&in)
			_, err := newEnv().engine(t).Evaluate(t.Context(), in)
			require.ErrorIs(t, err, model.ErrInvalid)
		})
	}
}

func TestOrganizationLookup(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.ID = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2X"
	_, err := fixture.engine(t).Evaluate(t.Context(), input())
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	fixture = newEnv()
	fixture.orgs.err = errBoom
	_, err = fixture.engine(t).Evaluate(t.Context(), input())
	requireReason(t, err, reason.Unavailable)
	require.ErrorIs(t, err, errBoom)
}

func TestMessageGates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		setup  func(*env, *policy.Input)
		reason reason.Reason
		cause  bool // the dependency error stays in the chain
	}{
		{"allowed from mismatch", func(_ *env, in *policy.Input) { in.Principal.AllowedFrom = "other@acme.com" }, reason.UnauthorizedScope, false},
		{"allowed from invalid", func(_ *env, in *policy.Input) { in.Principal.AllowedFrom = "not an address" }, reason.UnauthorizedScope, false},
		{"allowed from envelope mismatch", func(_ *env, in *policy.Input) {
			in.Principal.AllowedFrom = "billing@acme.com"
			in.EnvelopeFrom = "bounce@acme.com"
		}, reason.UnauthorizedScope, false},
		{"bound domain missing", func(_ *env, in *policy.Input) { in.Principal.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2Z" }, reason.UnauthorizedScope, false},
		{"bound domain lookup fails", func(e *env, in *policy.Input) {
			in.Principal.DomainID = domID
			e.domains.getErr = errBoom
		}, reason.Unavailable, true},
		{"bound to other domain", func(_ *env, in *policy.Input) { in.Principal.DomainID = dom2ID }, reason.UnauthorizedScope, false},
		{"bound domain envelope mismatch", func(_ *env, in *policy.Input) {
			in.Principal.DomainID = domID
			in.EnvelopeFrom = "x@pending.io"
		}, reason.UnauthorizedScope, false},
		{"unknown domain", func(_ *env, in *policy.Input) { in.From = "a@unknown.org" }, reason.DomainNotAligned, false},
		{"domain lookup fails", func(e *env, _ *policy.Input) { e.domains.byNameErr = errBoom }, reason.Unavailable, true},
		{"domain not verified", func(_ *env, in *policy.Input) { in.From = "a@pending.io" }, reason.DomainNotVerified, false},
		{"envelope not aligned", func(_ *env, in *policy.Input) { in.EnvelopeFrom = "bounce@other.org" }, reason.DomainNotAligned, false},
		{"missing stream scope", func(_ *env, in *policy.Input) {
			in.Stream = model.StreamMarketing
			in.Principal.Scopes = []model.Scope{model.ScopeSendTx}
		}, reason.UnauthorizedScope, false},
		{"marketing without unsubscribe", func(_ *env, in *policy.Input) { in.Stream = model.StreamMarketing }, reason.ComplianceMissing, false},
		{"marketing without one-click", func(_ *env, in *policy.Input) {
			in.Stream = model.StreamMarketing
			in.ListUnsubscribe = "<https://u.acme.com/x>"
			in.ListUnsubscribePost = "yes"
		}, reason.ComplianceMissing, false},
		{"suppression lookup fails", func(e *env, _ *policy.Input) { e.sups.err = errBoom }, reason.Unavailable, true},
		{"limiter fails", func(e *env, _ *policy.Input) { e.limiter = errLimiter{} }, reason.Unavailable, true},
		{"suspended tenant", func(e *env, _ *policy.Input) { e.orgs.org.TrustTier = model.TrustSuspended }, reason.SendingPaused, false},
		{"malware", func(e *env, _ *policy.Input) { e.scanner.res = ports.ScanResult{Signature: "Eicar-Test"} }, reason.MalwareDetected, false},
		{"scanner fails", func(e *env, _ *policy.Input) { e.scanner.err = errBoom }, reason.Unavailable, true},
		{"zero daily quota", func(e *env, _ *policy.Input) { e.orgs.org.DailySendQuota = 0 }, reason.QuotaExceeded, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture, in := newEnv(), input()
			tc.setup(fixture, &in)
			_, err := fixture.engine(t).Evaluate(t.Context(), in)
			requireReason(t, err, tc.reason)
			if tc.cause {
				require.ErrorIs(t, err, errBoom)
			}
		})
	}
}

func TestPassingBindingsAndSubdomain(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	in.From = "news@mail.eu.acme.com"
	in.EnvelopeFrom = "bounce@acme.com"
	in.Principal.DomainID = domID
	decision, err := fixture.engine(t).Evaluate(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, "acme.com", decision.Domain.Name)

	fixture, in = newEnv(), input()
	in.Principal.AllowedFrom = "Billing@acme.com"
	_, err = fixture.engine(t).Evaluate(t.Context(), in)
	require.NoError(t, err)
}

func TestMarketingCompliant(t *testing.T) {
	t.Parallel()
	in := input()
	in.Stream = model.StreamMarketing
	in.ListUnsubscribe = "<https://u.acme.com/x>, <mailto:u@acme.com>"
	in.ListUnsubscribePost = policy.OneClickValue
	_, err := newEnv().engine(t).Evaluate(t.Context(), in)
	require.NoError(t, err)
}

func TestSuppressionPartial(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.sups.list["bob@example.net"] = true
	decision, err := fixture.engine(t).Evaluate(t.Context(), input())
	require.NoError(t, err)
	assert.Equal(t, 1, decision.AcceptedCount())
	assert.True(t, decision.Recipients[0].Accepted())
	assert.Equal(t, reason.Suppressed, decision.Recipients[1].Reason)
}

func TestAllSuppressedSkipsRemainingGates(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.sups.list["ana@example.org"] = true
	fixture.sups.list["bob@example.net"] = true
	fixture.limiter = errLimiter{} // would fail closed if reached
	decision, err := fixture.engine(t).Evaluate(t.Context(), input())
	require.NoError(t, err)
	assert.Zero(t, decision.AcceptedCount())
	assert.Zero(t, fixture.scanner.calls)
}

func TestHourlyRate(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.OrgHourlyLimit = 3
	engine := fixture.engine(t)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.RateLimited)
	assert.Equal(t, "3600", rej.Metadata["retry_after"])

	fixture.clock.Advance(time.Hour)
	_, err = engine.Evaluate(t.Context(), input())
	require.NoError(t, err)

	in := input()
	in.Recipients = []string{"a@x.org", "b@x.org", "c@x.org", "d@x.org"}
	_, err = engine.Evaluate(t.Context(), in)
	rej = requireReason(t, err, reason.RateLimited)
	assert.Empty(t, rej.Metadata)
}

func TestDailyQuota(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.DailySendQuota = 2
	engine := fixture.engine(t)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	fixture.clock.Advance(30 * time.Minute)
	_, err = engine.Evaluate(t.Context(), input())
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Equal(t, "84600", rej.Metadata["retry_after"])
}

func TestMCPBudget(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.MCPHourlyBudget = 3
	engine := fixture.engine(t)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	rej := requireReason(t, err, reason.QuotaExceeded)
	assert.Contains(t, rej.Message, "MCP")
	assert.NotEmpty(t, rej.Metadata["retry_after"])

	// Live keys of the same organization are not limited by the budget.
	_, err = engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
}

// TestMCPBudgetPerOAuthGrant: an OAuth access token is budgeted per grant,
// so refresh rotation does not reset the budget, and each grant (another
// user's or another client's) has its own.
func TestMCPBudgetPerOAuthGrant(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.cfg.MCPHourlyBudget = 3
	engine := fixture.engine(t)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	in.Principal.CredentialID = ""
	in.Principal.GrantID = "ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	in.Principal.UserID = "usr_01JE5Z3W3Q8V7K2N4M6P8R0T2A"
	_, err := engine.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)

	other := in
	other.Principal.GrantID = "ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2B"
	_, err = engine.Evaluate(t.Context(), other)
	require.NoError(t, err, "another grant has its own budget")
}

func TestMCPBudgetDefault(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.DailySendQuota = 10000
	engine := fixture.engine(t)
	in := input()
	in.Principal.Kind = model.CredentialMCP
	for range 50 {
		_, err := engine.Evaluate(t.Context(), in)
		require.NoError(t, err)
	}
	_, err := engine.Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
}

func TestProbationCap(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.TrustTier = model.TrustProbation
	fixture.cfg.ProbationDailyCap = 2
	engine := fixture.engine(t)
	_, err := engine.Evaluate(t.Context(), input())
	require.NoError(t, err)
	_, err = engine.Evaluate(t.Context(), input())
	requireReason(t, err, reason.QuotaExceeded)
}

func TestProbationDefaultCap(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.orgs.org.TrustTier = model.TrustProbation
	engine := fixture.engine(t)
	for range policy.DefaultProbationDailyCap / 2 {
		_, err := engine.Evaluate(t.Context(), input())
		require.NoError(t, err)
	}
	_, err := engine.Evaluate(t.Context(), input())
	requireReason(t, err, reason.QuotaExceeded)
}

func TestPrecedence(t *testing.T) {
	t.Parallel()
	// Every gate would fail; the first one in order wins.
	fixture, in := newEnv(), input()
	in.Principal.AllowedFrom = "x@acme.com"
	in.From = "a@pending.io"
	in.Stream = model.StreamMarketing
	fixture.scanner.res = ports.ScanResult{Signature: "x"}
	_, err := fixture.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.UnauthorizedScope)

	fixture, in = newEnv(), input()
	in.From = "a@pending.io"
	in.Stream = model.StreamMarketing
	_, err = fixture.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.DomainNotVerified)

	fixture, in = newEnv(), input()
	in.Stream = model.StreamMarketing
	fixture.scanner.res = ports.ScanResult{Signature: "x"}
	_, err = fixture.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.ComplianceMissing)
	assert.Zero(t, fixture.scanner.calls)
}

func TestErrorMessagesContainNoLocalPart(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	in.From = "secret.person@unknown.org"
	_, err := fixture.engine(t).Evaluate(t.Context(), in)
	rej := requireReason(t, err, reason.DomainNotAligned)
	assert.NotContains(t, rej.Message, "secret.person")
}

// recordingLimiter counts the units granted per key.
type recordingLimiter struct {
	ports.RateLimiter
	used map[string]int
}

func (r *recordingLimiter) Allow(ctx context.Context, key string, limit ports.RateLimit, n int) (ports.RateDecision, error) {
	decision, err := r.RateLimiter.Allow(ctx, key, limit, n)
	if err == nil && decision.Allowed {
		r.used[key] += n
	}
	return decision, err
}

func (r *recordingLimiter) org() int {
	n := 0
	for k, v := range r.used {
		if strings.HasSuffix(k, ":send:hour") || strings.HasSuffix(k, ":send:day") {
			n += v
		}
	}
	return n
}

func TestRefusalsSpendNoOrgQuota(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		setup  func(*env, *policy.Input)
		reason reason.Reason
	}{
		{"suspended", func(e *env, _ *policy.Input) { e.orgs.org.TrustTier = model.TrustSuspended }, reason.SendingPaused},
		{"malware", func(e *env, _ *policy.Input) { e.scanner.res = ports.ScanResult{Signature: "Eicar-Test"} }, reason.MalwareDetected},
		{"scanner down", func(e *env, _ *policy.Input) { e.scanner.err = errBoom }, reason.Unavailable},
		{"mcp budget spent", func(e *env, in *policy.Input) {
			e.cfg.MCPHourlyBudget = 1
			in.Principal.Kind = model.CredentialMCP
		}, reason.QuotaExceeded},
		{"probation cap spent", func(e *env, _ *policy.Input) {
			e.orgs.org.TrustTier = model.TrustProbation
			e.cfg.ProbationDailyCap = 1
		}, reason.QuotaExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture, in := newEnv(), input()
			rec := &recordingLimiter{RateLimiter: fixture.limiter, used: map[string]int{}}
			fixture.limiter = rec
			tc.setup(fixture, &in)
			engine := fixture.engine(t)
			for range 5 {
				_, err := engine.Evaluate(t.Context(), in)
				requireReason(t, err, tc.reason)
			}
			assert.Zero(t, rec.org(), "the organization's rate and quota are untouched")
		})
	}
}

func TestDailyRefusalKeepsNarrowerCounters(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	rec := &recordingLimiter{RateLimiter: fixture.limiter, used: map[string]int{}}
	fixture.limiter = rec
	fixture.orgs.org.DailySendQuota = 1
	in.Principal.Kind = model.CredentialMCP
	_, err := fixture.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.QuotaExceeded)
	for k, v := range rec.used {
		assert.NotContains(t, k, ":send:day", "the daily quota was refused, so nothing was taken from it")
		assert.Equal(t, 2, v, k)
	}
}

func TestGateMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	fixture := newEnv()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	fixture.sups.list["bob@example.net"] = true
	deps := fixture.deps()
	deps.Meter = meter
	en, err := policy.New(deps, fixture.cfg, fixture.clock)
	require.NoError(t, err)
	_, err = en.Evaluate(t.Context(), input())
	require.NoError(t, err)
	fixture.scanner.err = errBoom
	_, err = en.Evaluate(t.Context(), input())
	requireReason(t, err, reason.Unavailable)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[string]string{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "concord_policy_") {
				continue // content metrics: TestContentMetrics
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				gate, _ := dp.Attributes.Value("gate")
				r, _ := dp.Attributes.Value("reason")
				got[m.Name] = gate.AsString() + "/" + r.AsString()
			}
		}
	}
	assert.Equal(t, map[string]string{
		"concord_policy_rejections_total":         "scan/UNAVAILABLE",
		"concord_policy_recipient_refusals_total": "/SUPPRESSED",
	}, got)
}

func dnsCheck(purpose model.DNSRecordPurpose, status model.DNSCheckStatus, required bool) model.DNSCheck {
	return model.DNSCheck{Record: model.DNSRecord{Purpose: purpose, Name: string(purpose) + ".acme.com", Required: required}, Status: status}
}

func TestDegradedDomain(t *testing.T) {
	t.Parallel()
	verified := []model.DNSCheck{
		dnsCheck(model.DNSOwnership, model.DNSCheckVerified, true),
		dnsCheck(model.DNSSPF, model.DNSCheckVerified, true),
		dnsCheck(model.DNSDKIM, model.DNSCheckVerified, true),
		dnsCheck(model.DNSDKIM, model.DNSCheckVerified, true),
		dnsCheck(model.DNSReturnPath, model.DNSCheckVerified, true),
		dnsCheck(model.DNSDMARC, model.DNSCheckVerified, true),
		dnsCheck(model.DNSMX, model.DNSCheckMissing, false),
	}
	with := func(i int, status model.DNSCheckStatus) []model.DNSCheck {
		out := slices.Clone(verified)
		out[i].Status = status
		return out
	}
	tests := []struct {
		name   string
		checks []model.DNSCheck
		block  string // substring of the refusal; empty means accepted with a warning
	}{
		{"dmarc missing warns", with(5, model.DNSCheckMissing), ""},
		{"spf include missing warns", with(1, model.DNSCheckMismatch), ""},
		{"ownership missing warns", with(0, model.DNSCheckMissing), ""},
		{"optional records are ignored", verified, ""},
		{"dkim mismatch blocks", with(3, model.DNSCheckMismatch), "fails its dkim DNS check (mismatch"},
		{"return path missing blocks", with(4, model.DNSCheckMissing), "fails its return_path DNS check"},
		{"dkim lookup error warns", with(2, model.DNSCheckError), ""},
		{"return path lookup error warns", with(4, model.DNSCheckError), ""},
		{"pending dkim check warns", with(3, model.DNSCheckPending), ""},
		{"a lookup error does not hide a mismatch", func() []model.DNSCheck {
			out := with(2, model.DNSCheckError)
			out[3].Status = model.DNSCheckMismatch
			return out
		}(), "fails its dkim DNS check (mismatch"},
		{"no stored checks blocks", nil, "has no verified dkim DNS record"},
		{"no return path check blocks", verified[:4], "has no verified return_path DNS record"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reader := sdkmetric.NewManualReader()
			fixture := newEnv()
			d := fixture.domains.byID[domID]
			d.Status = model.DomainDegradedDNS
			fixture.domains.byID[domID] = d
			fixture.domains.checks = map[model.DomainID][]model.DNSCheck{domID: tc.checks}
			deps := fixture.deps()
			deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
			en, err := policy.New(deps, fixture.cfg, fixture.clock)
			require.NoError(t, err)
			dec, err := en.Evaluate(t.Context(), input())
			if tc.block != "" {
				rej := requireReason(t, err, reason.DomainNotVerified)
				assert.Contains(t, rej.Message, tc.block)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []policy.Warning{policy.WarnDomainDNSDegraded}, dec.Warnings)
			assert.Equal(t, 2, dec.AcceptedCount())
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(t.Context(), &rm))
			found := false
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if m.Name != "concord_policy_warnings_total" {
						continue
					}
					found = true
					dp := m.Data.(metricdata.Sum[int64]).DataPoints[0]
					w, _ := dp.Attributes.Value("warning")
					assert.Equal(t, "domain_dns_degraded", w.AsString())
					assert.Equal(t, int64(1), dp.Value)
				}
			}
			assert.True(t, found, "the warning is counted")
		})
	}
}

func TestDegradedDomainChecksUnavailable(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	d := fixture.domains.byID[domID]
	d.Status = model.DomainDegradedDNS
	fixture.domains.byID[domID] = d
	fixture.domains.checksErr = errBoom
	_, err := fixture.engine(t).Evaluate(t.Context(), input())
	requireReason(t, err, reason.Unavailable)
}

func TestActiveDomainHasNoWarnings(t *testing.T) {
	t.Parallel()
	fixture := newEnv()
	fixture.domains.checksErr = errBoom // never read for an active domain
	dec, err := fixture.engine(t).Evaluate(t.Context(), input())
	require.NoError(t, err)
	assert.Empty(t, dec.Warnings)
}

func TestWarnOnce(t *testing.T) {
	t.Parallel()
	var e policy.Evaluation
	e.Warn(policy.WarnDomainDNSDegraded)
	e.Warn(policy.WarnDomainDNSDegraded)
	assert.Equal(t, []policy.Warning{policy.WarnDomainDNSDegraded}, e.Warnings)
}

// TestComplianceGatePlatformUnsubscribe: with the platform's headers on,
// marketing mail without any List-Unsubscribe passes (the delivery path
// adds one-click headers); a half-set or broken header is still refused,
// and without the platform's headers the gate refuses as before.
func TestComplianceGatePlatformUnsubscribe(t *testing.T) {
	t.Parallel()
	gate := policy.ComplianceGate{PlatformUnsubscribe: true}
	off := policy.ComplianceGate{}
	for _, tc := range []struct {
		name       string
		stream     model.Stream
		list, post string
		on, offOK  bool
	}{
		{"transactional without headers", model.StreamTransactional, "", "", true, true},
		{"marketing without headers", model.StreamMarketing, "", "", true, false},
		{"marketing with own one-click", model.StreamMarketing, "<https://u.acme.com/x>", policy.OneClickValue, true, true},
		{"marketing with list only", model.StreamMarketing, "<https://u.acme.com/x>", "", false, false},
		{"marketing with post only", model.StreamMarketing, "", policy.OneClickValue, false, false},
		{"marketing with wrong post", model.StreamMarketing, "<https://u.acme.com/x>", "yes", false, false},
		{"marketing with blank list", model.StreamMarketing, "   ", "", true, false},
	} {
		evaluation := &policy.Evaluation{Input: policy.Input{Stream: tc.stream, ListUnsubscribe: tc.list, ListUnsubscribePost: tc.post}}
		err := gate.Check(t.Context(), evaluation)
		if tc.on {
			require.NoError(t, err, tc.name)
		} else {
			requireReason(t, err, reason.ComplianceMissing)
		}
		err = off.Check(t.Context(), evaluation)
		if tc.offOK {
			require.NoError(t, err, tc.name)
		} else {
			requireReason(t, err, reason.ComplianceMissing)
		}
		assert.Empty(t, evaluation.Warnings, tc.name)
	}
}

// TestEngineWiresPlatformUnsubscribe: marketing mail without its own
// unsubscribe headers passes the compliance gate when the platform adds
// them, and still passes every later gate, so the reputation gates hold
// it like any other message.
func TestEngineWiresPlatformUnsubscribe(t *testing.T) {
	t.Parallel()
	newEngine := func(e *env) *policy.Engine {
		en, err := policy.New(e.deps(), policy.Config{PlatformUnsubscribe: true}, clock.NewManual(fixedNow))
		require.NoError(t, err)
		return en
	}
	marketing := func() policy.Input {
		in := input()
		in.Stream = model.StreamMarketing
		return in
	}

	fixture := newEnv()
	decision, err := newEngine(fixture).Evaluate(t.Context(), marketing())
	require.NoError(t, err)
	assert.Equal(t, 2, decision.AcceptedCount())
	assert.Equal(t, 1, fixture.rep.admitCall, "the anomaly gate counted the message")
	assert.NotEmpty(t, fixture.warmup.pools, "the warmup gate saw the message")

	fixture = newEnv()
	fixture.rep.breakers[model.OrgSubject(orgID, model.StreamMarketing).Key()] = openBreaker(model.OrgSubject(orgID, model.StreamMarketing), model.CauseComplaintRate, fixedNow.Add(time.Hour), false)
	_, err = newEngine(fixture).Evaluate(t.Context(), marketing())
	requireReason(t, err, reason.SendingPaused)

	fixture = newEnv()
	fixture.warmup.limited = true
	_, err = newEngine(fixture).Evaluate(t.Context(), marketing())
	requireReason(t, err, reason.RateLimited)
}
