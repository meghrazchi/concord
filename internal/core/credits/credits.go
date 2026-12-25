// Package credits is the organization's credit ledger (ADR-027 addendum
// 2026-12-16, credits and gift credits): gift credits and their reversals
// by platform staff, purchases and their reversals from the billing
// provider's confirmed payments, the usage entries for the credit the
// provider took off invoices, the periodic expiry of gifts, and the read
// side an organization sees.
//
// The ledger is append-only and the Mail Core is its only writer (the store
// enforces it: no UPDATE, DELETE or TRUNCATE for any role). An organization
// can read its balance and history and can never write them. Every grant
// and reversal by staff is audited in the organization's own log, in the
// transaction that writes the entry, with actor type staff.
//
// The ledger is the source of truth: internal/core/billingaccount mirrors it
// to the provider's customer balance and reads back what invoices used.
//
// Nothing here logs a reason, an address or a payment detail: logs name the
// organization, the staff identifier, the ticket and the amount.
package credits

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// Audit actions recorded in the organization's log.
const (
	// ActionGrant and ActionReverse are written with the staff actor type;
	// model.CreditAuditGrant and model.CreditAuditReverse are the same
	// strings, which the consistency check looks for.
	ActionGrant   = model.CreditAuditGrant
	ActionReverse = model.CreditAuditReverse
	// ActionExpire is written for the expiry of a gift, by the system.
	ActionExpire = "credit.expire"
	// ActionPurchase and ActionPurchaseReversed are written for a confirmed
	// provider payment and for its refund or dispute, by the billing service.
	ActionPurchase         = "credit.purchase"
	ActionPurchaseReversed = "credit.purchase_reversed"
)

// ServiceName is the actor of the entries and audit rows the core writes
// itself.
const ServiceName = "billing"

// Defaults of Config.
const (
	DefaultInterval = 5 * time.Minute
	pageSize        = 100
)

// Config tunes the periodic work. Zero fields take the defaults.
type Config struct {
	// Interval is the wait between the expiry pass and the consistency
	// check. Keep it at or under five minutes: the gauges the alerts read
	// are set by the check, and an alert that waits ten minutes needs a
	// sample in each of them.
	Interval time.Duration
}

// WithDefaults fills zero fields.
func (c Config) WithDefaults() Config {
	if c.Interval == 0 {
		c.Interval = DefaultInterval
	}
	return c
}

// Validate checks a configuration after WithDefaults.
func (c Config) Validate() error {
	if c.Interval < time.Minute || c.Interval > DefaultInterval {
		return model.Invalid("interval", "must be between 1m and 5m, so the gauges the alerts read are sampled in time")
	}
	return nil
}

// SettingsReader resolves catalog settings (settings.Service).
type SettingsReader interface {
	Effective(ctx context.Context, org model.Organization, key string) (settings.Effective, error)
}

// Deps are the service's dependencies. Optional: Logger and Meter.
type Deps struct {
	// Tx runs an entry and its audit row atomically.
	Tx ports.Transactor
	// Credits reads the ledger and runs the cross-tenant jobs.
	Credits ports.CreditStore
	// Orgs reads organizations.
	Orgs ports.OrganizationStore
	// Settings resolves billing.max_gift_credit_per_grant.
	Settings SettingsReader
	// Audit records the changes in the organization's log.
	Audit *audit.Recorder
	// IDs generates entry IDs.
	IDs ports.IDGenerator
	// Clock tells the time.
	Clock ports.Clock
	// Logger receives failures (nil discards them).
	Logger *slog.Logger
	// Meter records the metrics (nil records nothing). No metric has an
	// organization, staff or payment label.
	Meter metric.Meter
}

// Service is the credit ledger service.
type Service struct {
	deps Deps
	cfg  Config
	log  *slog.Logger

	grants    metric.Int64Counter
	reversals metric.Int64Counter
	purchases metric.Int64Counter
	expiries  metric.Int64Counter
	checks    metric.Int64Counter

	lastCheck      atomic.Int64
	lastExpiry     atomic.Int64
	mismatched     atomic.Int64
	missingAudit   atomic.Int64
	ledgersChecked atomic.Int64
}

// New returns the service. Errors: a missing dependency, or an invalid
// configuration.
func New(deps Deps, cfg Config) (*Service, error) {
	switch {
	case deps.Tx == nil, deps.Credits == nil, deps.Orgs == nil, deps.Settings == nil, deps.Audit == nil, deps.IDs == nil, deps.Clock == nil:
		return nil, errors.New("credits: Tx, Credits, Orgs, Settings, Audit, IDs and Clock are required")
	}
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("credits: %w", err)
	}
	service := &Service{deps: deps, cfg: cfg, log: deps.Logger}
	if service.log == nil {
		service.log = slog.New(slog.DiscardHandler)
	}
	meter := deps.Meter
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("credits")
	}
	if err := service.registerMetrics(meter); err != nil {
		return nil, err
	}
	return service, nil
}

// Config returns the effective configuration.
func (s *Service) Config() Config { return s.cfg }

func (s *Service) now() time.Time { return s.deps.Clock.Now() }

// authorizeRead admits a principal of an organization with credits:read.
func authorizeRead(principal model.Principal) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(model.ScopeCreditsRead) {
		return model.ErrPermissionDenied
	}
	return nil
}

// Overview is an organization's balance.
type Overview struct {
	// Balance is derived from the ledger, in the smallest currency unit.
	Balance int64
	// Currency is the ledger's currency.
	Currency string
	// NextExpiry is the soonest expiry of unused gift credit; At is zero
	// when no gift expires.
	NextExpiry model.ExpiringCredit
}

func (s *Service) overview(ctx context.Context, orgID model.OrgID) (Overview, error) {
	balance, err := s.deps.Credits.CreditBalance(ctx, orgID)
	if err != nil {
		return Overview{}, fmt.Errorf("credits: balance: %w", err)
	}
	expiry, err := s.deps.Credits.NextCreditExpiry(ctx, orgID, s.now())
	if err != nil {
		return Overview{}, fmt.Errorf("credits: next expiry: %w", err)
	}
	return Overview{Balance: balance.Amount, Currency: balance.Currency, NextExpiry: expiry}, nil
}

// Get returns the caller's balance (scope credits:read). Errors:
// ErrUnauthenticated, ErrPermissionDenied.
func (s *Service) Get(ctx context.Context, principal model.Principal) (Overview, error) {
	if err := authorizeRead(principal); err != nil {
		return Overview{}, err
	}
	return s.overview(ctx, principal.OrgID)
}

// List returns one page of the caller's ledger, newest first (scope
// credits:read). Errors: ErrUnauthenticated, ErrPermissionDenied, ErrInvalid
// for a malformed cursor.
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.CreditEntry], error) {
	if err := authorizeRead(principal); err != nil {
		return model.Page[model.CreditEntry]{}, err
	}
	entries, err := s.deps.Credits.ListCreditEntries(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.CreditEntry]{}, fmt.Errorf("credits: list: %w", err)
	}
	return entries, nil
}

// newEntryID returns a fresh entry ID.
func (s *Service) newEntryID() (model.CreditEntryID, error) {
	u, err := s.deps.IDs.NewUUID()
	if err != nil {
		return "", fmt.Errorf("credits: new id: %w", err)
	}
	return model.NewCreditEntryID(u), nil
}

// LedgerCurrency returns the currency an organization's ledger counts in
// (the default one while it is empty), the currency a purchase is priced in.
func (s *Service) LedgerCurrency(ctx context.Context, orgID model.OrgID) (string, error) {
	balance, err := s.deps.Credits.CreditBalance(ctx, orgID)
	if err != nil {
		return "", fmt.Errorf("credits: currency: %w", err)
	}
	return balance.Currency, nil
}
