package app

import (
	"fmt"
	"time"

	contentmemory "github.com/meghrazchi/concord/internal/core/contentscore/memory"
	"github.com/meghrazchi/concord/internal/core/contentscore/rspamd"
	"github.com/meghrazchi/concord/internal/core/policy"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// ContentEnv holds the content gates' settings (ADR-023 policy v2,
// docs/DELIVERABILITY.md §3). Zero scores take the defaults of package
// policy.
type ContentEnv struct {
	// ContentWarnScore is the lint score that warns
	// (CONCORD_CONTENT_WARN_SCORE, default 3).
	ContentWarnScore float64 `env:"CONTENT_WARN_SCORE"`
	// ContentRejectScore is the lint score that refuses probation mail
	// (CONCORD_CONTENT_REJECT_SCORE, default 5).
	ContentRejectScore float64 `env:"CONTENT_REJECT_SCORE"`
	// ContentRejectScoreEstablished is the lint score that refuses mail of
	// verified and enterprise organizations
	// (CONCORD_CONTENT_REJECT_SCORE_ESTABLISHED, default 10).
	ContentRejectScoreEstablished float64 `env:"CONTENT_REJECT_SCORE_ESTABLISHED"`
	// ContentScorerDriver selects the optional external spam scorer
	// (CONCORD_CONTENT_SCORER_DRIVER): empty (off, the default), rspamd,
	// or memory (development; refused in prod).
	ContentScorerDriver string `env:"CONTENT_SCORER_DRIVER"`
	// RspamdURL is the Rspamd normal worker for
	// CONCORD_CONTENT_SCORER_DRIVER=rspamd (CONCORD_RSPAMD_URL), for
	// example http://rspamd:11333.
	RspamdURL string `env:"RSPAMD_URL"`
	// RspamdTimeout bounds one check (CONCORD_RSPAMD_TIMEOUT, 100ms-10s,
	// default 2s).
	RspamdTimeout time.Duration `env:"RSPAMD_TIMEOUT" envDefault:"2s"`
	// SpamWarnScore is the external score that warns
	// (CONCORD_SPAM_WARN_SCORE, default 3).
	SpamWarnScore float64 `env:"SPAM_WARN_SCORE"`
	// SpamRejectScore is the external score that refuses probation mail
	// (CONCORD_SPAM_REJECT_SCORE, default 5).
	SpamRejectScore float64 `env:"SPAM_REJECT_SCORE"`
	// SpamScoreAllTiers scores the mail of every trust tier, not only
	// probation (CONCORD_SPAM_SCORE_ALL_TIERS); established mail is then
	// warned about, never refused.
	SpamScoreAllTiers bool `env:"SPAM_SCORE_ALL_TIERS"`
}

// contentConfig is the policy's content configuration.
func (c *Config) contentConfig() policy.ContentConfig {
	e := c.ContentEnv
	return policy.ContentConfig{
		WarnScore: e.ContentWarnScore, RejectScore: e.ContentRejectScore,
		EstablishedRejectScore: e.ContentRejectScoreEstablished, SpamWarnScore: e.SpamWarnScore,
		SpamRejectScore: e.SpamRejectScore, SpamScoreAllTiers: e.SpamScoreAllTiers,
	}
}

// validateContent checks the content variables.
func (c *Config) validateContent() []error {
	e := c.ContentEnv
	var errs []error
	switch {
	case e.ContentWarnScore < 0 || e.ContentRejectScore < 0 || e.ContentRejectScoreEstablished < 0 ||
		e.SpamWarnScore < 0 || e.SpamRejectScore < 0:
		errs = append(errs, config.Invalid("CONTENT_*", "scores must not be negative (0 uses the default)"))
	default:
		if err := c.contentConfig().Validate(); err != nil {
			errs = append(errs, config.Invalid("CONTENT_*", err.Error()))
		}
	}
	return append(errs, c.validateContentScorer()...)
}

// validateContentScorer checks the scorer driver and its variables.
func (c *Config) validateContentScorer() []error {
	e := c.ContentEnv
	var errs []error
	switch e.ContentScorerDriver {
	case "":
	case rspamd.Name:
		if e.RspamdURL == "" {
			errs = append(errs, config.Invalid("RSPAMD_URL", "is required when CONCORD_CONTENT_SCORER_DRIVER=rspamd"))
		}
		if e.RspamdTimeout < 100*time.Millisecond || e.RspamdTimeout > 10*time.Second {
			errs = append(errs, config.Invalid("RSPAMD_TIMEOUT", "must be between 100ms and 10s"))
		}
	case contentmemory.Name:
		if c.Env == config.EnvProd {
			errs = append(errs, config.Invalid("CONTENT_SCORER_DRIVER", "memory is not allowed when CONCORD_ENV=prod"))
		}
	default:
		errs = append(errs, config.Invalid("CONTENT_SCORER_DRIVER", "must be empty, rspamd or memory"))
	}
	return errs
}

// buildContentScorer returns the external spam scorer, or nil when
// CONCORD_CONTENT_SCORER_DRIVER is empty.
func buildContentScorer(cfg Config) (ports.ContentScorer, error) {
	contentEnv := cfg.ContentEnv
	switch contentEnv.ContentScorerDriver {
	case "":
		return nil, nil //nolint:nilnil // no scorer configured: the lint runs alone
	case rspamd.Name:
		s, err := rspamd.New(rspamd.Config{
			URL: contentEnv.RspamdURL, Timeout: contentEnv.RspamdTimeout, MaxBytes: int(cfg.MaxMessageBytes), Clock: clock.Real{},
		})
		if err != nil {
			return nil, fmt.Errorf("CONCORD_RSPAMD_URL: %w", err)
		}
		return s, nil
	case contentmemory.Name:
		return contentmemory.New(0), nil
	}
	return nil, fmt.Errorf("CONCORD_CONTENT_SCORER_DRIVER=%q: unknown driver", contentEnv.ContentScorerDriver)
}
