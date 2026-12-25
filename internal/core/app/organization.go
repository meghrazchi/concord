package app

import (
	"fmt"
	"log/slog"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// OrganizationEnv holds the organization life cycle settings
// (docs/COMPLIANCE.md §3, ADR-026).
type OrganizationEnv struct {
	// AdminToken is the service token platform staff tooling (concordctl
	// admin) presents to AdminService (CONCORD_ADMIN_TOKEN, at least 32
	// bytes, different from every other service token). Unset, AdminService
	// is not served and organizations cannot be suspended or restored.
	AdminToken string `env:"ADMIN_TOKEN"`
	// OrgPurge runs the purge of organizations whose 30-day deletion grace
	// period has ended in this process (CONCORD_ORG_PURGE, default true).
	OrgPurge bool `env:"ORG_PURGE" envDefault:"true"`
}

// validateOrganization checks the organization variables.
func (c *Config) validateOrganization() []error {
	token := c.AdminToken
	if token == "" {
		return nil
	}
	switch {
	case len(token) < rpc.MinServiceTokenBytes:
		return []error{config.Invalid("ADMIN_TOKEN", "must be at least 32 bytes")}
	case token == c.WorkerToken || token == c.ConsoleToken || token == c.EdgeToken || token == c.ReportsToken ||
		token == c.InboxToken || token == c.RelayToken:
		return []error{config.Invalid("ADMIN_TOKEN",
			"must differ from CONCORD_WORKER_TOKEN, CONCORD_CONSOLE_TOKEN, CONCORD_EDGE_TOKEN, CONCORD_REPORTS_TOKEN, CONCORD_INBOX_TOKEN and CONCORD_RELAY_TOKEN")}
	}
	return nil
}

// addOrganization serves OrganizationService to the console (when the
// console is on) and AdminService to platform staff (when CONCORD_ADMIN_TOKEN
// is set), and wires the purge of deleted organizations. creds ends the
// cached authentications of a locked organization on every replica, and so
// do the OAuth access tokens of the organization when OAuth is on.
func (c *Core) addOrganization(cfg Config, drivers Drivers, services *rpc.Services, creds *credential.Service,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	invalidator := organization.Invalidators{creds}
	if c.OAuth != nil {
		invalidator = append(invalidator, c.OAuth)
	}
	if c.Settings != nil {
		// A plan change drops the organization's cached settings at once.
		invalidator = append(invalidator, c.Settings)
	}
	svc, err := organization.New(organization.Deps{Tx: drivers.Tx, Audit: rec, Clock: clk, Invalidator: invalidator, Plans: c.Plans, Events: c.planEvents})
	if err != nil {
		return fmt.Errorf("app: organizations: %w", err)
	}
	if err := c.addCredits(cfg, drivers, services, clk, rec, log); err != nil {
		return err
	}
	if err := c.addBillingAccount(cfg, drivers, services, svc, clk, rec, log); err != nil {
		return err
	}
	if c.identity != nil {
		services.Organization = rpc.NewOrganizationHandler(svc, c.identity, log)
	}
	if cfg.AdminToken != "" {
		auth, err := rpc.NewServiceToken(rpc.AdminService, cfg.AdminToken)
		if err != nil {
			return fmt.Errorf("CONCORD_ADMIN_TOKEN: %w", err)
		}
		services.AdminAuthenticator = auth
		admin := rpc.NewAdminHandler(svc, log).WithTrackingCertificates(c.Domains).WithSettings(c.Settings).WithDomainDisputes(c.Domains)
		if c.BillingAccount != nil {
			admin.WithBilling(c.BillingAccount)
		}
		if c.Credits != nil {
			admin.WithCredits(c.Credits)
		}
		services.Admin = admin
	}
	if !cfg.OrgPurge {
		return nil
	}
	// The PostgreSQL blob driver has no eraser: its rows go with the organization.
	var blobErasure ports.BlobOrganizationEraser
	if eraser, ok := drivers.Blobs.(ports.BlobOrganizationEraser); ok {
		blobErasure = eraser
	}
	c.OrgPurger, err = organization.NewPurger(organization.PurgerDeps{
		Tx: drivers.Tx, Audit: rec, Organizations: drivers.Stores.OrganizationPurge, Retention: drivers.Stores.Retention,
		Blobs: drivers.Blobs, BlobErasure: blobErasure, Clock: clk, Logger: log, Meter: drivers.Meter,
	}, organization.PurgerConfig{})
	if err != nil {
		return fmt.Errorf("app: organization purge: %w", err)
	}
	return nil
}
