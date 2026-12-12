package app

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/identity"
	"github.com/meghrazchi/concord/internal/core/oauth"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// oauthEnabled reports whether the OAuth authorization server is served
// (CONCORD_OAUTH_RESOURCES is set).
func (c *Config) oauthEnabled() bool { return len(c.oauthResources()) > 0 }

// oauthResources parses CONCORD_OAUTH_RESOURCES (comma-separated).
func (c *Config) oauthResources() []string {
	var out []string
	for r := range strings.SplitSeq(c.OAuthResources, ",") {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// oauthConfig is the use case configuration of the CONCORD_OAUTH_*
// variables.
func (c *Config) oauthConfig() oauth.Config {
	return oauth.Config{
		Resources: c.oauthResources(), AccessTTL: c.OAuthAccessTTL, RefreshTTL: c.OAuthRefreshTTL,
		GrantTTL: c.OAuthGrantTTL,
	}
}

// validateOAuth checks the CONCORD_OAUTH_* variables. OAuth needs the
// console: consent runs in a console session and the state lives in the
// identity store.
func (c *Config) validateOAuth() []error {
	if !c.oauthEnabled() {
		return nil
	}
	var errs []error
	if !c.consoleEnabled() {
		errs = append(errs, config.Invalid("OAUTH_RESOURCES", "requires CONCORD_CONSOLE_TOKEN (consent runs in a console session)"))
	}
	for name, d := range map[string]time.Duration{
		"OAUTH_ACCESS_TTL": c.OAuthAccessTTL, "OAUTH_REFRESH_TTL": c.OAuthRefreshTTL, "OAUTH_GRANT_TTL": c.OAuthGrantTTL,
	} {
		if d < 0 {
			errs = append(errs, config.Invalid(name, "must not be negative (0 uses the default)"))
		}
	}
	for _, r := range c.oauthResources() {
		if _, ok := oauth.CanonicalResource(r); !ok {
			errs = append(errs, config.Invalid("OAUTH_RESOURCES", "must be comma-separated absolute http(s) URIs without query or fragment"))
			break
		} else if c.Env == config.EnvProd && !strings.HasPrefix(strings.ToLower(r), "https://") {
			errs = append(errs, config.Invalid("OAUTH_RESOURCES", "must be https URIs when CONCORD_ENV=prod"))
			break
		}
	}
	if len(errs) == 0 {
		if err := c.oauthConfig().WithDefaults().Validate(); err != nil {
			errs = append(errs, config.Invalid("OAUTH_ACCESS_TTL", "the access and refresh lifetimes must not exceed CONCORD_OAUTH_GRANT_TTL"))
		}
	}
	return errs
}

// addOAuthService serves OAuthService and authenticates OAuth access
// tokens on the tenant services when OAuth is enabled. It returns the
// service (nil when OAuth is off), whose purge job Start runs.
func addOAuthService(cfg Config, drivers Drivers, services *rpc.Services, sessions *identity.Service, limiter ports.RateLimiter,
	ids ports.IDGenerator, clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) (*oauth.Service, error) {
	if !cfg.oauthEnabled() {
		return nil, nil //nolint:nilnil // OAuth off: no service and no error.
	}
	if drivers.OAuth == nil || drivers.Identity == nil || sessions == nil {
		return nil, errors.New("app: CONCORD_OAUTH_RESOURCES: the console, its identity store and the OAuth store are required")
	}
	svc, err := oauth.New(oauth.Deps{
		Store: drivers.OAuth, Members: drivers.Identity, Sessions: sessions, Organizations: drivers.Stores.Organizations, Tx: drivers.Tx, Audit: rec,
		Limiter: limiter, IDs: ids, Clock: clk, Logger: log, Meter: drivers.Meter,
		Invalidations: drivers.OAuthInvalidations,
	}, cfg.oauthConfig())
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	services.OAuth = rpc.NewOAuthHandler(svc, log)
	services.AccessTokens = svc
	return svc, nil
}
