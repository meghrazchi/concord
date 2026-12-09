package policy_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/contentscore/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

const bodyText = "Thanks for your order. We are packing it now and will tell you as soon as it ships, usually in two days."

// message returns a well-formed message whose HTML part carries extra and
// whose extra parts follow.
func message(extra string, parts ...string) []byte {
	var b strings.Builder
	b.WriteString("From: Acme <billing@acme.com>\r\nTo: ana@example.org\r\nSubject: Your receipt\r\n" +
		"Date: " + fixedNow.Format(time.RFC1123Z) + "\r\nMessage-ID: <m1@acme.com>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"o\"\r\n\r\n--o\r\nContent-Type: multipart/alternative; boundary=\"a\"\r\n\r\n" +
		"--a\r\nContent-Type: text/plain\r\n\r\n" + bodyText + "\r\n" +
		"--a\r\nContent-Type: text/html\r\n\r\n<p>" + bodyText + "</p>" + extra + "\r\n--a--\r\n")
	for _, p := range parts {
		b.WriteString("--o\r\n" + p + "\r\n")
	}
	b.WriteString("--o--\r\n")
	return []byte(b.String())
}

// Content of increasing lint scores with the default rules.
var (
	contentClean  = message(`<a href="https://acme.com/orders/1">Your order</a>`)
	contentWarn   = message(`<a href="https://bit.ly/x">Your order</a>`)                 // URL_SHORTENER 3
	contentProbe  = message(`<a href="https://acme.com/x" onclick="x()">Your order</a>`) // HTML_SCRIPT 5
	contentEstRej = message("", "Content-Type: application/octet-stream\r\n"+            // DANGEROUS_ATTACHMENT 10
		"Content-Disposition: attachment; filename=\"setup.exe\"\r\n\r\nMZ")
)

func TestContentLintTiers(t *testing.T) {
	t.Parallel()
	type want struct {
		reject bool
		warn   bool
	}
	cases := []struct {
		name    string
		tier    model.TrustTier
		content []byte
		want    want
	}{
		{"probation clean", model.TrustProbation, contentClean, want{}},
		{"probation warn", model.TrustProbation, contentWarn, want{warn: true}},
		{"probation reject", model.TrustProbation, contentProbe, want{reject: true}},
		{"verified clean", model.TrustVerified, contentClean, want{}},
		{"verified warn", model.TrustVerified, contentWarn, want{warn: true}},
		{"verified probation-level score warns", model.TrustVerified, contentProbe, want{warn: true}},
		{"verified reject", model.TrustVerified, contentEstRej, want{reject: true}},
		{"enterprise probation-level score warns", model.TrustEnterpriseDedicated, contentProbe, want{warn: true}},
		{"enterprise reject", model.TrustEnterpriseDedicated, contentEstRej, want{reject: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture, in := newEnv(), input()
			fixture.orgs.org.TrustTier = tc.tier
			in.Content = tc.content
			decision, err := fixture.engine(t).Evaluate(t.Context(), in)
			if tc.want.reject {
				rej := requireReason(t, err, reason.ContentRejected)
				assert.NotEmpty(t, rej.Metadata["content_rules"])
				assert.NotEmpty(t, rej.Metadata["content_score"])
				assert.NotContains(t, rej.Message, "setup.exe", "no content is echoed")
				assert.NotContains(t, rej.Message, "onclick")
				assert.Zero(t, fixture.scanner.calls, "a refused message never reaches the scanner")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want.warn, slicesContains(decision.Warnings, policy.WarnContentLint), decision.Warnings)
			assert.Equal(t, 1, fixture.scanner.calls)
		})
	}
}

func slicesContains(ws []policy.Warning, w policy.Warning) bool {
	for _, x := range ws {
		if x == w {
			return true
		}
	}
	return false
}

func TestContentRejectionNamesRules(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	fixture.orgs.org.TrustTier = model.TrustProbation
	in.Content = message(`<a href="https://bit.ly/x" onclick="x()">x</a>`)
	_, err := fixture.engine(t).Evaluate(t.Context(), in)
	rej := requireReason(t, err, reason.ContentRejected)
	assert.Equal(t, "HTML_SCRIPT,URL_SHORTENER", rej.Metadata["content_rules"])
	assert.Equal(t, "8", rej.Metadata["content_score"])
	assert.Contains(t, rej.Message, "HTML_SCRIPT, URL_SHORTENER (score 8, limit 5)")
}

func TestContentRulesInDecision(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	in.Content = message(`<img src="https://acme.com/a.png">`)
	decision, err := fixture.engine(t).Evaluate(t.Context(), in)
	require.NoError(t, err)
	assert.Equal(t, []string{"LOW_TEXT_IMAGE_RATIO", "IMAGE_NO_ALT"}, decision.ContentRules, "findings below the warn score are recorded")
	assert.Empty(t, decision.Warnings)
}

func TestContentThresholdsConfigurable(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	fixture.cfg.Content = policy.ContentConfig{WarnScore: 1, RejectScore: 2, EstablishedRejectScore: 3}
	in.Content = contentWarn
	_, err := fixture.engine(t).Evaluate(t.Context(), in)
	requireReason(t, err, reason.ContentRejected)

	for name, cfg := range map[string]policy.ContentConfig{
		"warn above reject":        {WarnScore: 6},
		"reject above established": {RejectScore: 11},
		"spam warn above reject":   {SpamWarnScore: 6},
	} {
		fixture := newEnv()
		fixture.cfg.Content = cfg
		_, err := policy.New(fixture.deps(), fixture.cfg, fixture.clock)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
}

func TestContentLintCanceled(t *testing.T) {
	t.Parallel()
	fixture, in := newEnv(), input()
	in.Content = contentClean
	engine := fixture.engine(t)
	ctx := &cancelAfter{Context: t.Context(), left: 0}
	_, err := engine.Evaluate(ctx, in)
	requireReason(t, err, reason.Unavailable)
	assert.Zero(t, fixture.scanner.calls)
}

// cancelAfter is a context that ends after left calls to Err, so the
// gates before the content lint (which never call Err) still run.
type cancelAfter struct {
	context.Context
	left int
}

func (c *cancelAfter) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

func spamEnv(tier model.TrustTier, all bool) (*env, *memory.Scorer) {
	fixture := newEnv()
	fixture.orgs.org.TrustTier = tier
	fixture.cfg.Content.SpamScoreAllTiers = all
	return fixture, memory.New(len(contentClean) + 10)
}

func (e *env) spamEngine(t *testing.T, scorer *memory.Scorer) *policy.Engine {
	t.Helper()
	deps := e.deps()
	deps.ContentScorer = scorer
	en, err := policy.New(deps, e.cfg, e.clock)
	require.NoError(t, err)
	return en
}

func TestSpamScoreGate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		tier      model.TrustTier
		all       bool
		score     float64
		fail      error
		content   []byte
		reason    reason.Reason
		warning   policy.Warning
		wantCalls int
	}{
		{name: "probation pass", tier: model.TrustProbation, score: 2.9, wantCalls: 1},
		{name: "probation warn", tier: model.TrustProbation, score: 3, warning: policy.WarnSpamScore, wantCalls: 1},
		{name: "probation reject", tier: model.TrustProbation, score: 5, reason: reason.SpamScoreTooHigh, wantCalls: 1},
		{name: "probation unavailable", tier: model.TrustProbation, fail: model.ErrUnavailable, reason: reason.Unavailable, wantCalls: 1},
		{name: "probation too large", tier: model.TrustProbation, content: message(strings.Repeat("<p>more text</p>", 20)), reason: reason.MessageTooLarge, wantCalls: 1},
		{name: "verified not scored", tier: model.TrustVerified, score: 50},
		{name: "verified scored warns", tier: model.TrustVerified, all: true, score: 50, warning: policy.WarnSpamScore, wantCalls: 1},
		{name: "verified unavailable sends", tier: model.TrustVerified, all: true, fail: model.ErrUnavailable, warning: policy.WarnSpamScoreUnavailable, wantCalls: 1},
		{name: "enterprise too large sends", tier: model.TrustEnterpriseDedicated, all: true, content: message(strings.Repeat("<p>more text</p>", 20)), warning: policy.WarnSpamScoreUnavailable, wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture, scorer := spamEnv(tc.tier, tc.all)
			scorer.Set(ports.ContentScore{Score: tc.score, Symbols: []string{"MISSING_MID"}})
			scorer.Fail(tc.fail)
			in := input()
			in.Content = contentClean
			if tc.content != nil {
				in.Content = tc.content
			}
			decision, err := fixture.spamEngine(t, scorer).Evaluate(t.Context(), in)
			assert.Equal(t, tc.wantCalls, scorer.Calls())
			if tc.reason != "" {
				rej := requireReason(t, err, tc.reason)
				if tc.reason == reason.SpamScoreTooHigh {
					assert.Equal(t, "5", rej.Metadata["spam_score"])
				}
				return
			}
			require.NoError(t, err)
			if tc.warning != "" {
				assert.Contains(t, decision.Warnings, tc.warning)
			} else {
				assert.Empty(t, decision.Warnings)
			}
		})
	}
}

func TestLintContent(t *testing.T) {
	t.Parallel()
	fixture, scorer := spamEnv(model.TrustProbation, false)
	scorer.Set(ports.ContentScore{Score: 4, Symbols: []string{"R_X"}})
	engine := fixture.spamEngine(t, scorer)
	rep, err := engine.LintContent(t.Context(), orgID, contentWarn)
	require.NoError(t, err)
	assert.InDelta(t, 3, rep.Score, 0)
	assert.Equal(t, policy.VerdictWarn, rep.Verdict)
	assert.InDelta(t, policy.DefaultContentWarnScore, rep.WarnScore, 0)
	assert.InDelta(t, policy.DefaultContentRejectScore, rep.RejectScore, 0)
	require.Len(t, rep.Findings, 1)
	assert.Equal(t, contentlint.URLShortener, rep.Findings[0].Code)
	assert.NotEmpty(t, rep.Findings[0].Fix)
	assert.Equal(t, 1, rep.Findings[0].Count)
	require.NotNil(t, rep.Spam)
	assert.Equal(t, policy.VerdictWarn, rep.Spam.Verdict)
	assert.Equal(t, []string{"R_X"}, rep.Spam.Symbols)
	assert.Equal(t, []string{"URL_SHORTENER"}, rep.Codes())

	scorer.Fail(model.ErrUnavailable)
	rep, err = engine.LintContent(t.Context(), orgID, contentEstRej)
	require.NoError(t, err, "an unavailable scorer is reported, not an error")
	assert.Equal(t, policy.VerdictReject, rep.Verdict)
	assert.Equal(t, policy.VerdictUnavailable, rep.Spam.Verdict)

	fixture.orgs.org.TrustTier = model.TrustVerified
	rep, err = engine.LintContent(t.Context(), orgID, contentProbe)
	require.NoError(t, err)
	assert.Equal(t, policy.VerdictWarn, rep.Verdict, "established thresholds")
	assert.InDelta(t, policy.DefaultContentEstablishedRejectScore, rep.RejectScore, 0)
	assert.Nil(t, rep.Spam, "the scorer runs for probation only")

	_, err = engine.LintContent(t.Context(), "org_other", contentClean)
	require.ErrorIs(t, err, model.ErrUnauthenticated)
	_, err = engine.LintContent(&cancelAfter{Context: t.Context()}, orgID, contentClean)
	requireReason(t, err, reason.Unavailable)
	fixture.orgs.err = errBoom
	_, err = engine.LintContent(t.Context(), orgID, contentClean)
	requireReason(t, err, reason.Unavailable)
}

func TestContentMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	fixture, scorer := spamEnv(model.TrustProbation, false)
	scorer.Set(ports.ContentScore{Score: 1})
	deps := fixture.deps()
	deps.Meter = sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test")
	deps.ContentScorer = scorer
	en, err := policy.New(deps, fixture.cfg, fixture.clock)
	require.NoError(t, err)
	in := input()
	in.Content = contentWarn
	_, err = en.Evaluate(t.Context(), in)
	require.NoError(t, err)
	_, err = en.LintContent(t.Context(), orgID, contentProbe)
	require.NoError(t, err)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	sums := map[string][]string{}
	histograms := 0
	for _, scopeMetrics := range rm.ScopeMetrics {
		for _, instrument := range scopeMetrics.Metrics {
			switch data := instrument.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					labels := make([]string, 0, dp.Attributes.Len())
					for _, kv := range dp.Attributes.ToSlice() {
						labels = append(labels, string(kv.Key)+"="+kv.Value.AsString())
					}
					sums[instrument.Name] = append(sums[instrument.Name], strings.Join(labels, ","))
				}
			case metricdata.Histogram[float64]:
				assert.Equal(t, "concord_content_lint_duration_seconds", instrument.Name)
				for _, dp := range data.DataPoints {
					histograms += int(dp.Count)
				}
			}
		}
	}
	assert.Equal(t, []string{"rule=URL_SHORTENER"}, sums["concord_content_lint_findings_total"], "only gate evaluations count")
	assert.Equal(t, []string{"tier=probation,verdict=warn"}, sums["concord_content_lint_verdicts_total"])
	assert.Equal(t, []string{"tier=probation,verdict=pass"}, sums["concord_content_spam_verdicts_total"])
	assert.Equal(t, 1, histograms)
	for name, labels := range sums {
		for _, l := range labels {
			assert.NotContains(t, l, "org", name)
		}
	}
}
