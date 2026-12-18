package app

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"

	"github.com/meghrazchi/concord/internal/billing"
	billingfile "github.com/meghrazchi/concord/internal/billing/file"
	billingmemory "github.com/meghrazchi/concord/internal/billing/memory"
	billingstripe "github.com/meghrazchi/concord/internal/billing/stripe"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/billingaccount"
	"github.com/meghrazchi/concord/internal/core/billingexport"
	"github.com/meghrazchi/concord/internal/core/organization"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/config"
)

// Billing drivers (CONCORD_BILLING_DRIVER). Empty turns the export off, the
// state of a self-hosted deployment without billing (ADR-027).
const (
	BillingDriverOff    = ""
	BillingDriverMemory = billingmemory.Name
	BillingDriverFile   = billingfile.Name
	BillingDriverStripe = billingstripe.Name
)

// billingExportConfig is the billing exporter configuration (zero fields take the
// defaults).
func (c *Config) billingExportConfig() billingexport.Config {
	return billingexport.Config{
		Interval: c.BillingExportInterval, Grace: c.BillingExportGrace,
		LookbackDays: c.BillingExportLookbackDays, BatchSize: c.BillingExportBatch,
	}
}

// billingAccountConfig is the billing account service configuration (zero
// fields take the defaults).
func (c *Config) billingAccountConfig() billingaccount.Config {
	return billingaccount.Config{Interval: c.BillingAccountInterval, ReturnURL: c.BillingReturnURL}
}

// stripeWebhookSecrets splits CONCORD_STRIPE_WEBHOOK_SECRET.
func (c *Config) stripeWebhookSecrets() []string {
	var secrets []string
	for _, secret := range strings.Split(c.StripeWebhookSecret, ",") {
		if secret = strings.TrimSpace(secret); secret != "" {
			secrets = append(secrets, secret)
		}
	}
	return secrets
}

// validateStripe checks the variables of the stripe driver. Errors name the
// variable, never the value.
func (c *Config) validateStripe() []error {
	var errs []error
	if !strings.HasPrefix(c.StripeAPIKey, "sk_") && !strings.HasPrefix(c.StripeAPIKey, "rk_") {
		errs = append(errs, config.Invalid("STRIPE_API_KEY", "is required with the stripe driver: a secret (sk_) or restricted (rk_) key"))
	}
	secrets := c.stripeWebhookSecrets()
	if len(secrets) == 0 {
		errs = append(errs, config.Invalid("STRIPE_WEBHOOK_SECRET", "is required with the stripe driver: the endpoint's signing secret (whsec_), comma-separated while rotating"))
	}
	for _, secret := range secrets {
		if !strings.HasPrefix(secret, "whsec_") {
			errs = append(errs, config.Invalid("STRIPE_WEBHOOK_SECRET", "every secret must be a Stripe signing secret (whsec_)"))
			break
		}
	}
	return errs
}

// validateBillingReturn checks CONCORD_BILLING_RETURN_URL: an absolute URL,
// https in production.
func (c *Config) validateBillingReturn() []error {
	if c.BillingReturnURL == "" {
		return nil
	}
	target, err := url.Parse(c.BillingReturnURL)
	if err != nil || target.Host == "" || (target.Scheme != "https" && (c.Env == config.EnvProd || target.Scheme != "http")) {
		return []error{config.Invalid("BILLING_RETURN_URL", "must be an absolute https URL of the console's billing page")}
	}
	return nil
}

// validateBillingDriver checks what the selected driver needs.
func (c *Config) validateBillingDriver() []error {
	switch c.BillingDriver {
	case BillingDriverMemory:
		if c.Env == config.EnvProd {
			return []error{config.Invalid("BILLING_DRIVER", "memory forgets every report on restart; use file in production")}
		}
	case BillingDriverFile:
		if c.BillingFilePath == "" {
			return []error{config.Invalid("BILLING_FILE_PATH", "is required when BILLING_DRIVER is file")}
		}
	case BillingDriverStripe:
		return c.validateStripe()
	default:
		return []error{config.Invalid("BILLING_DRIVER", fmt.Sprintf("unknown driver %q (off, memory, file, stripe)", c.BillingDriver))}
	}
	return nil
}

// validateBilling checks the CONCORD_BILLING_* variables.
func (c *Config) validateBilling() []error {
	if c.BillingDriver == BillingDriverOff {
		return nil
	}
	if errs := c.validateBillingDriver(); len(errs) > 0 {
		return errs
	}
	if errs := c.validateBillingReturn(); len(errs) > 0 {
		return errs
	}
	if c.BillingAccountInterval < 0 {
		return []error{config.Invalid("BILLING_ACCOUNT_INTERVAL", "must not be negative (0 uses the default)")}
	}
	if c.BillingExportInterval < 0 || c.BillingExportGrace < 0 || c.BillingExportLookbackDays < 0 || c.BillingExportBatch < 0 {
		return []error{config.Invalid("BILLING_EXPORT_*", "must not be negative (0 uses the default)")}
	}
	if err := c.billingExportConfig().WithDefaults().Validate(); err != nil {
		return []error{config.Invalid("BILLING_EXPORT_*", err.Error())}
	}
	return nil
}

// buildBillingProvider returns the configured driver (nil when billing is
// off) and what closes it.
func buildBillingProvider(cfg Config, clk clock.Clock, plans *plan.Catalog) (billing.Provider, io.Closer, error) {
	switch cfg.BillingDriver {
	case BillingDriverOff:
		return nil, nil, nil
	case BillingDriverMemory:
		memory := billingmemory.New()
		if secrets := cfg.stripeWebhookSecrets(); len(secrets) > 0 {
			memory.WithWebhookSecret(secrets[0]) // development: signed webhooks without Stripe
		}
		return memory, nil, nil
	case BillingDriverFile:
		provider, err := billingfile.Open(cfg.BillingFilePath, clk.Now)
		if err != nil {
			return nil, nil, fmt.Errorf("app: CONCORD_BILLING_FILE_PATH: %w", err)
		}
		return provider, provider, nil
	case BillingDriverStripe:
		if err := plans.RequireStripePrices(); err != nil {
			return nil, nil, fmt.Errorf("app: CONCORD_BILLING_DRIVER=stripe needs a Stripe price for every plan that is sold: %w", err)
		}
		provider, err := billingstripe.New(billingstripe.Config{
			APIKey: cfg.StripeAPIKey, WebhookSecrets: cfg.stripeWebhookSecrets(), PlanForProduct: plans.PlanForProduct, Now: clk.Now,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("app: stripe billing driver: %w", err)
		}
		return provider, nil, nil
	default:
		return nil, nil, errors.New("app: unknown billing driver")
	}
}

// addBilling wires the usage exporter when CONCORD_BILLING_DRIVER is set.
func (c *Core) addBilling(cfg Config, drivers Drivers, clk clock.Clock, log *slog.Logger) error {
	provider, closer, err := buildBillingProvider(cfg, clk, c.Plans)
	if err != nil || provider == nil {
		return err
	}
	c.billingCloser = closer
	c.billingProvider = provider
	c.BillingExporter, err = billingexport.New(billingexport.Deps{
		Billing: drivers.Stores.Billing, Organizations: drivers.Stores.Organizations, Provider: provider,
		Clock: clk, Logger: log, Meter: drivers.Meter,
	}, cfg.billingExportConfig())
	if err != nil {
		return fmt.Errorf("app: billing export: %w", err)
	}
	log.Info("billing export enabled", "billing_driver", provider.Name(), "interval", c.BillingExporter.Config().Interval.String())
	return nil
}

// addBillingAccount wires the payment state machine, the grace expiry and
// the hosted pages over the billing driver, and turns on their RPCs: the
// BillingService for organizations, the payment method sync of AdminService
// and the webhook of EdgeService. It needs the organization service (plan
// changes) and does nothing while billing is off.
func (c *Core) addBillingAccount(cfg Config, drivers Drivers, services *rpc.Services, orgs *organization.Service,
	clk clock.Clock, rec *audit.Recorder, log *slog.Logger,
) error {
	if c.billingProvider == nil {
		return nil
	}
	var members billingaccount.MemberLister
	if drivers.Identity != nil {
		members = drivers.Identity
	}
	var creditLedger billingaccount.CreditLedger
	if c.Credits != nil {
		creditLedger = c.Credits
	}
	var err error
	c.BillingAccount, err = billingaccount.New(billingaccount.Deps{
		Provider: c.billingProvider, Store: drivers.Stores.Billing, Orgs: drivers.Stores.Organizations, Tx: drivers.Tx, Audit: rec,
		Plans: c.Plans, PlanSetter: orgs, Settings: c.Settings, Members: members, Credits: creditLedger, Clock: clk, Logger: log, Meter: drivers.Meter,
	}, cfg.billingAccountConfig())
	if err != nil {
		return fmt.Errorf("app: billing account: %w", err)
	}
	services.Billing = rpc.NewBillingHandler(c.BillingAccount, log)
	return nil
}

// closeBilling closes the billing driver.
func (c *Core) closeBilling() error {
	if c.billingCloser == nil {
		return nil
	}
	if err := c.billingCloser.Close(); err != nil {
		return fmt.Errorf("app: close billing driver: %w", err)
	}
	return nil
}
