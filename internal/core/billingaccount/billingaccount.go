// Package billingaccount connects an organization's plan to the billing
// provider (ADR-027 addendum 2026-12-16): it turns provider webhooks into
// plan changes and payment state, moves an organization to the restricted
// plan when a payment stays unpaid after the grace period, opens the hosted
// checkout and customer portal pages, and applies the catalog's payment
// methods to the provider's configuration.
//
// The Mail Core stays the owner of plans and quotas. The provider only says
// what happened: a failed payment starts a grace period during which the
// organization keeps sending; when it ends the core assigns the restricted
// plan through organization.Service.SetPlan, and the normal quota gate does
// the rest. A payment gives the previous plan back. No data is deleted, and
// a provider outage never stops sending: this package is not on the send
// path.
//
// It also creates the provider's customer of a new organization and keeps the
// credit ledger and the provider's customer balance together.
//
// Every webhook event is verified by the driver, deduplicated by its event
// ID and mapped to an organization through the customer reference, which
// belongs to exactly one organization, so an event for one organization can
// never change another. Nothing here logs an email address or a secret.
package billingaccount

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credits"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// ServiceName is the actor of the changes this package makes: the audit
// entries and the plan changes name it.
const ServiceName = "billing"

// Audit actions recorded in the organization's log.
const (
	ActionPaymentFailed    = "billing.payment_failed"
	ActionPaymentRecovered = "billing.payment_recovered"
	ActionRestricted       = "billing.restricted"
)

// Outcomes of one webhook event, the label of the events metric and the
// answer to the edge.
const (
	OutcomeApplied         = "applied"
	OutcomeDuplicate       = "duplicate"
	OutcomeIgnored         = "ignored"
	OutcomePending         = "pending"
	OutcomeUnknownCustomer = "unknown_customer"
	OutcomeNoCustomer      = "no_customer"
	OutcomeUnknownPrice    = "unknown_price"
	OutcomeUnchanged       = "unchanged"
	// OutcomeCreditRejected: the payment could not be credited (another
	// currency than the ledger's); staff correct it by hand.
	OutcomeCreditRejected = "credit_rejected"
)

// Defaults of Config.
const (
	DefaultInterval      = 10 * time.Minute
	DefaultEventRetained = 14 * 24 * time.Hour
	DefaultDriftInterval = 24 * time.Hour
	statePageSize        = 100
)

// Config tunes the periodic work. Zero fields take the defaults.
type Config struct {
	// Interval is the wait between grace checks.
	Interval time.Duration
	// EventRetention is how long webhook event IDs are remembered for replay
	// protection. It must exceed the provider's retry window (Stripe retries
	// for three days) and the signature tolerance.
	EventRetention time.Duration
	// DriftInterval is the wait between comparisons of the payment method
	// configuration with the catalog.
	DriftInterval time.Duration
	// ReturnURL is where the provider's hosted pages send the customer back
	// (the console's billing page). Empty turns checkout and the portal off.
	ReturnURL string
}

// WithDefaults fills zero fields.
func (c Config) WithDefaults() Config {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	if c.EventRetention == 0 {
		c.EventRetention = DefaultEventRetained
	}
	if c.DriftInterval == 0 {
		c.DriftInterval = DefaultDriftInterval
	}
	return c
}

// Validate checks a configuration after WithDefaults. Errors name the field.
func (c Config) Validate() error {
	var errs []error
	if c.Interval < time.Minute {
		errs = append(errs, model.Invalid("interval", "must be at least 1m"))
	}
	if c.EventRetention < 4*24*time.Hour {
		errs = append(errs, model.Invalid("event_retention", "must be at least 4 days, longer than the provider retries"))
	}
	if c.DriftInterval < time.Hour {
		errs = append(errs, model.Invalid("drift_interval", "must be at least 1h"))
	}
	return errors.Join(errs...)
}

// PlanSetter assigns a plan (organization.Service).
type PlanSetter interface {
	SetPlan(ctx context.Context, org model.OrgID, service, name, requestID string) (model.Organization, error)
}

// SettingsReader resolves catalog settings (settings.Service).
type SettingsReader interface {
	Effective(ctx context.Context, org model.Organization, key string) (settings.Effective, error)
	ForPlan(ctx context.Context, key string, forPlan plan.Plan) (settings.Effective, error)
}

// CreditLedger is the credits service as the billing account uses it: the
// ledger entries a payment or a refund of a credit purchase causes, and the
// currency a purchase is priced in. Each method is idempotent on the
// payment.
type CreditLedger interface {
	RecordPurchase(ctx context.Context, in credits.PurchaseInput) (string, error)
	ReversePurchase(ctx context.Context, orgID model.OrgID, provider, paymentID string) (string, error)
	LedgerCurrency(ctx context.Context, orgID model.OrgID) (string, error)
	LedgerState(ctx context.Context, orgID model.OrgID) (model.CreditBalance, []model.CreditEntry, error)
	RecordUsage(ctx context.Context, in credits.UsageInput) (string, error)
	ReturnUsage(ctx context.Context, orgID model.OrgID, provider, invoiceID string) (string, error)
}

// MemberLister lists an organization's members, to find the billing contact
// (identity store).
type MemberLister interface {
	ListMembers(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.Membership], error)
}

// Deps are the service's dependencies. Optional: Members, Logger, Meter.
type Deps struct {
	// Provider is the billing driver.
	Provider billing.Provider
	// Store holds customer references, payment state and event IDs.
	Store ports.BillingStore
	// Orgs reads organizations.
	Orgs ports.OrganizationStore
	// Tx runs a state change and its audit entry atomically.
	Tx ports.Transactor
	// Audit records the changes in the organization's log.
	Audit *audit.Recorder
	// Plans is the plan catalog.
	Plans *plan.Catalog
	// PlanSetter changes an organization's plan.
	PlanSetter PlanSetter
	// Settings resolves billing.payment_grace_days and
	// billing.payment_methods.
	Settings SettingsReader
	// Credits receives credit purchases and their reversals. Nil makes the
	// service ignore them and refuse credit checkouts.
	Credits CreditLedger
	// Members finds the billing contact: the oldest owner. Nil sends none.
	Members MemberLister
	// Clock tells the time.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing). No metric has an
	// organization, customer or event label.
	Meter metric.Meter
}

// Service is the billing account service.
type Service struct {
	deps Deps
	cfg  Config
	log  *slog.Logger

	events      metric.Int64Counter
	signature   metric.Int64Counter
	transitions metric.Int64Counter
	checks      metric.Int64Counter
	driftRows   metric.Int64Counter
	provisions  metric.Int64Counter
	creditSyncs metric.Int64Counter

	lastGraceCheck atomic.Int64
	inGrace        atomic.Int64
	restricted     atomic.Int64
	methodDrift    atomic.Int64
	lastDriftCheck atomic.Int64

	lastProvision   atomic.Int64
	lastCreditSync  atomic.Int64
	creditDriftOrgs atomic.Int64
	creditDrift     atomic.Int64
}

// New returns the service. Errors: a missing dependency, or an invalid
// configuration.
func New(deps Deps, cfg Config) (*Service, error) {
	switch {
	case deps.Provider == nil, deps.Store == nil, deps.Orgs == nil, deps.Tx == nil, deps.Audit == nil, deps.Plans == nil,
		deps.PlanSetter == nil, deps.Settings == nil, deps.Clock == nil:
		return nil, errors.New("billingaccount: Provider, Store, Orgs, Tx, Audit, Plans, PlanSetter, Settings and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("billingaccount: %w", err)
	}
	service := &Service{deps: deps, cfg: cfg, log: deps.Logger}
	if service.log == nil {
		service.log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("billingaccount")
	}
	if err := service.registerMetrics(meter); err != nil {
		return nil, err
	}
	return service, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) registerMetrics(meter metric.Meter) error {
	var err error
	if s.events, err = meter.Int64Counter("concord_billing_webhook_events_total",
		metric.WithDescription("Billing provider webhook events by event type and outcome."), metric.WithUnit("{event}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if s.signature, err = meter.Int64Counter("concord_billing_webhook_signature_failures_total",
		metric.WithDescription("Billing provider webhook requests whose signature did not verify."), metric.WithUnit("{request}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if s.transitions, err = meter.Int64Counter("concord_billing_grace_transitions_total",
		metric.WithDescription("Payment state transitions by kind (grace_started, restricted, recovered, plan_restored)."), metric.WithUnit("{transition}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if s.checks, err = meter.Int64Counter("concord_billing_grace_checks_total",
		metric.WithDescription("Grace expiry passes by result (ok, error)."), metric.WithUnit("{pass}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if s.driftRows, err = meter.Int64Counter("concord_billing_payment_method_sync_total",
		metric.WithDescription("Payment method configuration comparisons by result (ok, drift, error)."), metric.WithUnit("{check}")); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	if err := s.registerReconcileMetrics(meter); err != nil {
		return err
	}
	return s.registerGauges(meter)
}

// observeValue is the callback of a gauge that reports an atomic value.
func observeValue(value *atomic.Int64) metric.Int64ObservableOption {
	return metric.WithInt64Callback(func(_ context.Context, observer metric.Int64Observer) error {
		observer.Observe(value.Load())
		return nil
	})
}

func (s *Service) registerGauges(meter metric.Meter) error {
	errs := make([]error, 0, 5)
	_, err := meter.Int64ObservableGauge("concord_billing_grace_check_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last grace expiry pass that ended without an error; 0 before the first."),
		metric.WithUnit("s"), observeValue(&s.lastGraceCheck))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_organizations_in_grace",
		metric.WithDescription("Organizations whose payment failed and that still send, at the last grace check."),
		metric.WithUnit("{organization}"), observeValue(&s.inGrace))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_organizations_restricted",
		metric.WithDescription("Organizations the core moved to the restricted plan for an unpaid invoice, at the last grace check."),
		metric.WithUnit("{organization}"), observeValue(&s.restricted))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_payment_method_drift",
		metric.WithDescription("Plans whose payment method configuration at the provider differs from the catalog, at the last comparison."),
		metric.WithUnit("{plan}"), observeValue(&s.methodDrift))
	errs = append(errs, err)
	_, err = meter.Int64ObservableGauge("concord_billing_payment_method_check_last_success_timestamp_seconds",
		metric.WithDescription("Unix time of the last payment method comparison that ended without an error; 0 before the first."),
		metric.WithUnit("s"), observeValue(&s.lastDriftCheck))
	errs = append(errs, err)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("billingaccount: metric: %w", err)
	}
	return nil
}
