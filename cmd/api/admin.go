package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/platform/workload"
	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/staffapi"
)

// adminServiceName is the default CONCORD_SERVICE_NAME of the admin role.
const adminServiceName = "concord-admin"

// maxAdminSessionTTL is the longest staff session an operator may configure.
const maxAdminSessionTTL = 12 * time.Hour

// adminConfig is the configuration of the admin role (ADR-026): the staff
// console's backend. Every secret comes from OpenBao through ExternalSecrets
// and is never logged.
type adminConfig struct {
	config.Base
	// CoreURL is the Mail Core base URL, for example http://core:8080.
	CoreURL string `env:"CORE_URL,required"`
	// AdminOrigin is the staff console's origin (CONCORD_ADMIN_ORIGIN): the
	// only Origin an unsafe request may carry; https when CONCORD_ENV=prod.
	AdminOrigin string `env:"ADMIN_ORIGIN,required"`
	// Config holds the Zero Trust and service-identity variables shared with
	// the staff MCP server.
	staff.Config
	// SessionKey signs staff session cookies (CONCORD_ADMIN_SESSION_KEY, at
	// least 32 bytes; rotating it signs everyone out).
	SessionKey string `env:"ADMIN_SESSION_KEY,required"`
	// SessionTTL is the session lifetime (CONCORD_ADMIN_SESSION_TTL).
	SessionTTL time.Duration `env:"ADMIN_SESSION_TTL" envDefault:"2h"`
}

// Validate checks the admin variables; Base is validated separately.
func (c *adminConfig) Validate() error {
	if u, err := url.Parse(c.CoreURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return config.Invalid("CORE_URL", "must be an absolute http(s) URL")
	}
	if err := c.ValidateStaff(); err != nil {
		return err
	}
	if len(c.SessionKey) < 32 {
		return config.Invalid("ADMIN_SESSION_KEY", "must be at least 32 bytes")
	}
	if c.SessionKey == c.AdminToken || c.SessionKey == c.IngressToken {
		return config.Invalid("ADMIN_SESSION_KEY", "must differ from the admin token and the ingress token")
	}
	if err := c.validateOrigin(); err != nil {
		return err
	}
	if c.SessionTTL < time.Minute || c.SessionTTL > maxAdminSessionTTL {
		return config.Invalid("ADMIN_SESSION_TTL", "must be between 1m and 12h")
	}
	return nil
}

// validateOrigin checks CONCORD_ADMIN_ORIGIN.
func (c *adminConfig) validateOrigin() error {
	u, err := url.Parse(c.AdminOrigin)
	if err != nil || u.Host == "" || u.Path != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return config.Invalid("ADMIN_ORIGIN", "must be an origin such as https://staff.example.com")
	}
	if c.Env == config.EnvProd && u.Scheme != "https" {
		return config.Invalid("ADMIN_ORIGIN", "must use https when CONCORD_ENV=prod (the session cookie is Secure)")
	}
	return nil
}

// runAdmin loads the admin configuration and runs the admin role.
func runAdmin(ctx context.Context, environ map[string]string) int {
	prog := service.Program{Name: adminServiceName}
	var cfg adminConfig
	opts := []config.Option{config.WithDefaults(map[string]string{"SERVICE_NAME": adminServiceName})}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(prog, err)
	}
	return service.RunProgram(ctx, prog, cfg.Base, setupAdmin(cfg))
}

// setupAdmin builds the staff console backend handler.
func setupAdmin(cfg adminConfig) service.Setup {
	return func(_ context.Context, deps service.Deps) (http.Handler, error) {
		identity, roster, err := cfg.LoadIdentity()
		if err != nil {
			return nil, fmt.Errorf("admin: %w", err)
		}
		sessions, err := staff.NewSessionCodec([]byte(cfg.SessionKey), cfg.SessionTTL, nil)
		if err != nil {
			return nil, fmt.Errorf("admin: %w", err)
		}
		httpClient := workload.Wrap(&http.Client{Timeout: coreTimeout}, cfg.WorkloadTokenFile)
		admin, err := staff.NewAdmin(corev1connect.NewAdminServiceClient(httpClient, cfg.CoreURL), cfg.AdminToken, deps.Logger)
		if err != nil {
			return nil, fmt.Errorf("admin: %w", err)
		}
		opts := staffapi.Options{
			Admin: admin, Identity: identity, Roster: roster, Sessions: sessions, Origin: cfg.AdminOrigin, Logger: deps.Logger,
		}
		if deps.Telemetry != nil {
			opts.Meter = deps.Telemetry.Meter(adminServiceName)
		}
		return staffapi.New(opts)
	}
}
