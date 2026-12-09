package policy

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/policy/contentlint"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Content defaults (ADR-023 policy v2, docs/DELIVERABILITY.md §3). Scores
// are compared with >=.
const (
	// DefaultContentWarnScore: a lint score from here on is accepted with
	// the content_lint warning.
	DefaultContentWarnScore = 3.0
	// DefaultContentRejectScore: a lint score from here on refuses mail of
	// organizations on probation (and suspended ones, which never get this
	// far).
	DefaultContentRejectScore = 5.0
	// DefaultContentEstablishedRejectScore: a lint score from here on
	// refuses mail of verified and enterprise organizations.
	DefaultContentEstablishedRejectScore = 10.0
	// DefaultSpamWarnScore: an external (Rspamd) score from here on is
	// accepted with the spam_score warning.
	DefaultSpamWarnScore = 3.0
	// DefaultSpamRejectScore: an external score from here on refuses mail
	// of organizations on probation (ADR-023: >= 5 blocks, >= 3 warns).
	DefaultSpamRejectScore = 5.0
)

// ContentConfig configures the content gates.
type ContentConfig struct {
	// WarnScore is the lint score that warns (CONCORD_CONTENT_WARN_SCORE).
	WarnScore float64
	// RejectScore is the lint score that refuses probation mail
	// (CONCORD_CONTENT_REJECT_SCORE).
	RejectScore float64
	// EstablishedRejectScore is the lint score that refuses mail of
	// verified and enterprise organizations
	// (CONCORD_CONTENT_REJECT_SCORE_ESTABLISHED).
	EstablishedRejectScore float64
	// SpamWarnScore is the external score that warns
	// (CONCORD_SPAM_WARN_SCORE).
	SpamWarnScore float64
	// SpamRejectScore is the external score that refuses probation mail
	// (CONCORD_SPAM_REJECT_SCORE).
	SpamRejectScore float64
	// SpamScoreAllTiers scores every organization's mail with the external
	// scorer, not only probation mail (CONCORD_SPAM_SCORE_ALL_TIERS). Mail of
	// established organizations is then warned about, never refused, and
	// sent with the lint alone while the scorer is unavailable.
	SpamScoreAllTiers bool
	// Limits bound the lint's work; zero values use the defaults.
	Limits contentlint.Limits
}

func (c ContentConfig) withDefaults() ContentConfig {
	def := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.WarnScore, DefaultContentWarnScore)
	def(&c.RejectScore, DefaultContentRejectScore)
	def(&c.EstablishedRejectScore, DefaultContentEstablishedRejectScore)
	def(&c.SpamWarnScore, DefaultSpamWarnScore)
	def(&c.SpamRejectScore, DefaultSpamRejectScore)
	return c
}

// Validate reports thresholds that cannot work together.
func (c ContentConfig) Validate() error {
	c = c.withDefaults()
	switch {
	case c.WarnScore > c.RejectScore:
		return model.Invalid("content_warn_score", "must not exceed the reject score")
	case c.RejectScore > c.EstablishedRejectScore:
		return model.Invalid("content_reject_score", "must not exceed the established reject score")
	case c.SpamWarnScore > c.SpamRejectScore:
		return model.Invalid("spam_warn_score", "must not exceed the spam reject score")
	}
	return nil
}

// Content warnings.
const (
	// WarnContentLint: the lint score reached the warn threshold.
	WarnContentLint Warning = "content_lint"
	// WarnSpamScore: the external spam score reached the warn threshold
	// (or the reject threshold of an established organization).
	WarnSpamScore Warning = "spam_score"
	// WarnSpamScoreUnavailable: the external scorer failed and an
	// established organization's message was sent on the lint alone.
	WarnSpamScoreUnavailable Warning = "spam_score_unavailable"
)

// Verdict is the outcome of a content check.
type Verdict string

// Verdicts.
const (
	VerdictPass   Verdict = "pass"
	VerdictWarn   Verdict = "warn"
	VerdictReject Verdict = "reject"
	// VerdictUnavailable: the external scorer could not score the message.
	VerdictUnavailable Verdict = "unavailable"
)

// ContentFinding is one lint rule a message breaks.
type ContentFinding struct {
	// Rule is the rule with its code, weight, summary and fix.
	contentlint.Rule
	// Count is how often the rule matched.
	Count int
}

// SpamResult is the external scorer's verdict.
type SpamResult struct {
	// Verdict is pass, warn, reject or unavailable.
	Verdict Verdict
	// Score is the external score (0 when unavailable).
	Score float64
	// WarnScore and RejectScore are the thresholds applied.
	WarnScore, RejectScore float64
	// Symbols names the scorer rules that matched.
	Symbols []string
}

// ContentReport is the content verdict of one message for its sender.
type ContentReport struct {
	// Score is the lint score.
	Score float64
	// Verdict is what the content_lint gate does with the message.
	Verdict Verdict
	// WarnScore and RejectScore are the sender's lint thresholds.
	WarnScore, RejectScore float64
	// Findings are the broken rules, highest weight first.
	Findings []ContentFinding
	// Spam is the external verdict; nil when the scorer does not run for
	// this sender.
	Spam *SpamResult
}

// Codes returns the rule codes of the findings.
func (r ContentReport) Codes() []string {
	out := make([]string, len(r.Findings))
	for i, f := range r.Findings {
		out[i] = string(f.Code)
	}
	return out
}

// established reports whether tier gets the established thresholds.
func established(tier model.TrustTier) bool {
	return tier == model.TrustVerified || tier == model.TrustEnterpriseDedicated
}

// content runs the lint and the external scorer for the gates and for
// Engine.LintContent.
type content struct {
	cfg      ContentConfig
	scorer   ports.ContentScorer
	findings metric.Int64Counter
	verdicts metric.Int64Counter
	spam     metric.Int64Counter
	latency  metric.Float64Histogram
}

func newContent(meter metric.Meter, cfg ContentConfig, scorer ports.ContentScorer) (*content, error) {
	contentCheck := &content{cfg: cfg.withDefaults(), scorer: scorer}
	var err error
	if contentCheck.findings, err = meter.Int64Counter("concord_content_lint_findings_total",
		metric.WithDescription("Content lint rules broken by messages at the content_lint gate, by rule.")); err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	if contentCheck.verdicts, err = meter.Int64Counter("concord_content_lint_verdicts_total",
		metric.WithDescription("Content lint verdicts at the content_lint gate, by verdict and trust tier.")); err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	if contentCheck.spam, err = meter.Int64Counter("concord_content_spam_verdicts_total",
		metric.WithDescription("External spam score verdicts at the spam_score gate, by verdict and trust tier.")); err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	if contentCheck.latency, err = meter.Float64Histogram("concord_content_lint_duration_seconds",
		metric.WithDescription("Time to lint one message at the content_lint gate."), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25)); err != nil {
		return nil, fmt.Errorf("policy: metrics: %w", err)
	}
	return contentCheck, nil
}

// lint scores raw for tier.
func (c *content) lint(ctx context.Context, tier model.TrustTier, raw []byte, now time.Time) (ContentReport, error) {
	rep, err := contentlint.Lint(ctx, raw, contentlint.Options{Now: now, Limits: c.cfg.Limits})
	if err != nil {
		return ContentReport{}, fmt.Errorf("content lint: %w", err)
	}
	out := ContentReport{
		Score: rep.Score, WarnScore: c.cfg.WarnScore, RejectScore: c.cfg.RejectScore,
		Findings: make([]ContentFinding, len(rep.Findings)),
	}
	if established(tier) {
		out.RejectScore = c.cfg.EstablishedRejectScore
	}
	for i, f := range rep.Findings {
		rule, _ := contentlint.Lookup(f.Code)
		out.Findings[i] = ContentFinding{Rule: rule, Count: f.Count}
	}
	out.Verdict = verdict(out.Score, out.WarnScore, out.RejectScore)
	return out, nil
}

func verdict(score, warn, reject float64) Verdict {
	switch {
	case score >= reject:
		return VerdictReject
	case score >= warn:
		return VerdictWarn
	}
	return VerdictPass
}

// spamApplies reports whether the external scorer runs for tier.
func (c *content) spamApplies(tier model.TrustTier) bool {
	return c.scorer != nil && (!established(tier) || c.cfg.SpamScoreAllTiers)
}

// score asks the external scorer. An established organization is never
// refused on the external score: a reject verdict is reported as warn.
func (c *content) score(ctx context.Context, tier model.TrustTier, raw []byte) (*SpamResult, error) {
	res := &SpamResult{WarnScore: c.cfg.SpamWarnScore, RejectScore: c.cfg.SpamRejectScore}
	s, err := c.scorer.Score(ctx, raw)
	if err != nil {
		res.Verdict = VerdictUnavailable
		return res, fmt.Errorf("spam scorer: %w", err)
	}
	res.Score, res.Symbols = s.Score, s.Symbols
	res.Verdict = verdict(s.Score, res.WarnScore, res.RejectScore)
	if res.Verdict == VerdictReject && established(tier) {
		res.Verdict = VerdictWarn
	}
	return res, nil
}

// formatScore renders a score for messages and metadata.
func formatScore(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// ContentLintGate runs the built-in content lint (docs/DELIVERABILITY.md §2
// gate 9, §3). A score at the sender's reject threshold refuses the message
// with CONTENT_REJECTED naming the broken rules (never the content); a score
// at the warn threshold accepts it with the content_lint warning. The
// thresholds depend on the trust tier: probation mail is refused from
// RejectScore, established mail only from EstablishedRejectScore. It is
// CPU-only and spends nothing.
type ContentLintGate struct {
	c *content
}

// Name implements Gate.
func (ContentLintGate) Name() string { return "content_lint" }

// Check implements Gate.
func (g ContentLintGate) Check(ctx context.Context, evaluation *Evaluation) error {
	tier := evaluation.Organization.TrustTier
	start := time.Now()
	rep, err := g.c.lint(ctx, tier, evaluation.Input.Content, evaluation.Now)
	if err != nil {
		return unavailable("content lint", err)
	}
	g.c.latency.Record(ctx, time.Since(start).Seconds())
	for _, finding := range rep.Findings {
		g.c.findings.Add(ctx, 1, metric.WithAttributes(attribute.String("rule", string(finding.Code))))
	}
	g.c.verdicts.Add(ctx, 1, metric.WithAttributes(
		attribute.String("verdict", string(rep.Verdict)), attribute.String("tier", string(tier))))
	evaluation.contentRules = rep.Codes()
	switch rep.Verdict {
	case VerdictReject:
		codes := strings.Join(rep.Codes(), ",")
		return &model.RejectionError{
			Reason: reason.ContentRejected,
			Message: "the content breaks the content rules " + strings.Join(rep.Codes(), ", ") + " (score " +
				formatScore(rep.Score) + ", limit " + formatScore(rep.RejectScore) +
				"); fix them (POST /v1/messages/lint explains each rule) and send again",
			Metadata: map[string]string{"content_rules": codes, "content_score": formatScore(rep.Score)},
		}
	case VerdictWarn:
		evaluation.Warn(WarnContentLint)
	case VerdictPass, VerdictUnavailable:
	}
	return nil
}

// SpamScoreGate asks the optional external scorer (Rspamd) for a spam
// score (docs/DELIVERABILITY.md §2 gate 11). It runs for probation mail
// when a scorer is configured, and for every tier with SpamScoreAllTiers.
// Probation mail fails closed: a score at SpamRejectScore is
// SPAM_SCORE_TOO_HIGH, content above the scorer's size limit is
// MESSAGE_TOO_LARGE and an unreachable scorer is UNAVAILABLE (retryable).
// Established mail is only warned about, and sent on the lint alone while
// the scorer is unavailable. It spends nothing.
type SpamScoreGate struct {
	c *content
}

// Name implements Gate.
func (SpamScoreGate) Name() string { return "spam_score" }

// Check implements Gate.
func (g SpamScoreGate) Check(ctx context.Context, evaluation *Evaluation) error {
	tier := evaluation.Organization.TrustTier
	if !g.c.spamApplies(tier) {
		return nil
	}
	res, err := g.c.score(ctx, tier, evaluation.Input.Content)
	g.c.spam.Add(ctx, 1, metric.WithAttributes(
		attribute.String("verdict", string(res.Verdict)), attribute.String("tier", string(tier))))
	switch {
	case err != nil && established(tier):
		evaluation.Warn(WarnSpamScoreUnavailable)
		return nil
	case errors.Is(err, model.ErrInvalid):
		return reject(reason.MessageTooLarge, "messages of organizations on probation are spam-scored, "+
			"and this one is larger than the scorer accepts; send a smaller message")
	case err != nil:
		return unavailable("spam scorer", err)
	}
	switch res.Verdict {
	case VerdictReject:
		return &model.RejectionError{
			Reason: reason.SpamScoreTooHigh,
			Message: "the spam score is " + formatScore(res.Score) + " (limit " + formatScore(res.RejectScore) +
				" on probation); reduce spam signals and send again",
			Metadata: map[string]string{"spam_score": formatScore(res.Score)},
		}
	case VerdictWarn:
		evaluation.Warn(WarnSpamScore)
	case VerdictPass, VerdictUnavailable:
	}
	return nil
}

// LintContent returns the content verdict of raw (a complete message) for
// the organization without sending it or spending any quota: the lint
// findings and, when the external scorer runs for the organization's
// tier, its score (an unavailable scorer is reported, not an error). It
// records no gate metrics. Errors: model.ErrUnauthenticated for an unknown
// organization; UNAVAILABLE when the organization cannot be read or ctx
// ends.
func (en *Engine) LintContent(ctx context.Context, org model.OrgID, raw []byte) (ContentReport, error) {
	organization, err := en.orgs.GetOrganization(ctx, org)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return ContentReport{}, model.ErrUnauthenticated
	case err != nil:
		return ContentReport{}, unavailable("organization", err)
	}
	rep, err := en.content.lint(ctx, organization.TrustTier, raw, en.clock.Now())
	if err != nil {
		return ContentReport{}, unavailable("content lint", err)
	}
	if en.content.spamApplies(organization.TrustTier) {
		spam, err := en.content.score(ctx, organization.TrustTier, raw)
		if err != nil {
			spam.Verdict = VerdictUnavailable // reported in the verdict, not returned
		}
		rep.Spam = spam
	}
	return rep, nil
}
