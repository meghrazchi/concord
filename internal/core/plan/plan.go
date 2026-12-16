// Package plan holds Concord's plans (ADR-027): named sets of limits that
// ship with the core as plans.yaml. The quota gate and GetPlanLimits read
// them through a Catalog; an organization selects one by name
// (model.Organization.Plan). Plans are code, so changing a limit is a pull
// request and every replica agrees on it.
package plan

import (
	"bytes"
	_ "embed" // plans.yaml ships inside the binary.
	"errors"
	"fmt"
	"regexp"
	"sort"

	"go.yaml.in/yaml/v3"

	"github.com/meghrazchi/concord/internal/core/model"
)

//go:embed plans.yaml
var embeddedPlans []byte

// Limits are the limits of one plan.
type Limits struct {
	// DailySends is the recipients accepted per UTC day across all streams.
	DailySends int `yaml:"daily_sends"`
	// Mailboxes is the number of mailboxes.
	Mailboxes int `yaml:"mailboxes"`
	// StorageBytes is the mailbox storage.
	StorageBytes int64 `yaml:"storage_bytes"`
	// MCPHourlyBudget is the recipients one MCP credential may send to per
	// hour.
	MCPHourlyBudget int `yaml:"mcp_hourly_budget"`
	// MaxBodyRetentionDays bounds the transactional body retention.
	MaxBodyRetentionDays int `yaml:"max_body_retention_days"`
}

// Intervals a paid plan is billed at.
const (
	IntervalMonthly = "monthly"
	IntervalYearly  = "yearly"
)

// Billing holds what ties a plan to the billing provider (ADR-027
// addendum 2026-12-16): the provider's Price IDs, so the provider stays a
// mapping and plans.yaml stays the source of limits. The free and the
// restricted plans have none.
type Billing struct {
	// Prices maps a billing interval (monthly, yearly) to a Stripe Price ID.
	Prices map[string]string `yaml:"stripe_prices"`
	// UsagePrice is the metered Stripe Price ID added to the subscription;
	// empty when the plan has none.
	UsagePrice string `yaml:"stripe_usage_price"`
}

// Plan is a named set of limits.
type Plan struct {
	// Name is the plan's key in plans.yaml.
	Name string
	// Limits are the plan's limits.
	Limits
	// Billing is the plan's provider Prices.
	Billing
	// PaymentMethods are the methods the plan offers, narrowing or widening
	// the platform's billing.payment_methods; empty means the platform
	// value applies.
	PaymentMethods []string
}

// entry is one plan as plans.yaml spells it.
type entry struct {
	Limits         `yaml:",inline"`
	Billing        `yaml:",inline"`
	PaymentMethods []string `yaml:"payment_methods"`
}

type file struct {
	Version        int              `yaml:"version"`
	DefaultPlan    string           `yaml:"default_plan"`
	RestrictedPlan string           `yaml:"restricted_plan"`
	Plans          map[string]entry `yaml:"plans"`
}

// Catalog is an immutable set of plans.
type Catalog struct {
	plans          map[string]Plan
	defaultPlan    string
	restrictedPlan string
}

// Default returns the catalog shipped with the core (plans.yaml).
func Default() (*Catalog, error) { return Parse(embeddedPlans) }

// Parse reads a plans file. Errors name the offending plan or field.
func Parse(data []byte) (*Catalog, error) {
	var parsed file
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("plan: parse: %w", err)
	}
	if parsed.Version != 1 {
		return nil, fmt.Errorf("plan: unsupported plans file version %d", parsed.Version)
	}
	catalog := &Catalog{plans: make(map[string]Plan, len(parsed.Plans)), defaultPlan: parsed.DefaultPlan, restrictedPlan: parsed.RestrictedPlan}
	var errs []error
	for name, planEntry := range parsed.Plans {
		if err := validate(name, planEntry.Limits); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := validateBilling(name, planEntry); err != nil {
			errs = append(errs, err)
			continue
		}
		catalog.plans[name] = Plan{Name: name, Limits: planEntry.Limits, Billing: planEntry.Billing, PaymentMethods: planEntry.PaymentMethods}
	}
	for field, name := range map[string]string{"default_plan": parsed.DefaultPlan, "restricted_plan": parsed.RestrictedPlan} {
		if _, ok := catalog.plans[name]; !ok {
			errs = append(errs, fmt.Errorf("plan: %s %q is not a plan", field, name))
		}
	}
	errs = append(errs, catalog.validatePrices(parsed)...)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return catalog, nil
}

// priceIDPattern is the shape of a Stripe Price ID.
var priceIDPattern = regexp.MustCompile(`^price_[A-Za-z0-9]{6,64}$`)

// validateBilling checks one plan's prices and payment methods.
func validateBilling(name string, planEntry entry) error {
	for interval, priceID := range planEntry.Prices {
		if interval != IntervalMonthly && interval != IntervalYearly {
			return fmt.Errorf("plan %q: stripe_prices has the unknown interval %q (monthly, yearly)", name, interval)
		}
		if !priceIDPattern.MatchString(priceID) {
			return fmt.Errorf("plan %q: stripe_prices.%s is not a Stripe Price ID", name, interval)
		}
	}
	if planEntry.UsagePrice != "" && !priceIDPattern.MatchString(planEntry.UsagePrice) {
		return fmt.Errorf("plan %q: stripe_usage_price is not a Stripe Price ID", name)
	}
	seen := map[string]bool{}
	for _, method := range planEntry.PaymentMethods {
		if !model.ValidPaymentMethod(method) {
			return fmt.Errorf("plan %q: payment_methods has the unknown method %q", name, method)
		}
		if seen[method] {
			return fmt.Errorf("plan %q: payment_methods lists %q twice", name, method)
		}
		seen[method] = true
	}
	return nil
}

// validatePrices checks what spans plans: the free and restricted plans
// carry no prices (they are not bought), and a Price ID names one plan.
func (c *Catalog) validatePrices(parsed file) []error {
	var errs []error
	owner := map[string]string{}
	names := make([]string, 0, len(parsed.Plans))
	for name := range parsed.Plans {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		planEntry := parsed.Plans[name]
		ids := make([]string, 0, 3)
		for _, interval := range []string{IntervalMonthly, IntervalYearly} {
			if id := planEntry.Prices[interval]; id != "" {
				ids = append(ids, id)
			}
		}
		if planEntry.UsagePrice != "" {
			ids = append(ids, planEntry.UsagePrice)
		}
		if len(ids) > 0 && (name == parsed.DefaultPlan || name == parsed.RestrictedPlan) {
			errs = append(errs, fmt.Errorf("plan %q: the default and the restricted plan are not bought, so they carry no Stripe prices", name))
		}
		for _, id := range ids {
			if other, taken := owner[id]; taken && other != name {
				errs = append(errs, fmt.Errorf("plan %q: Stripe price %s already belongs to plan %q", name, id, other))
			}
			owner[id] = name
		}
	}
	return errs
}

// RequireStripePrices checks that billing through Stripe can work: every
// plan that is bought (not the default and not the restricted one) has a
// monthly Stripe Price ID. The core calls it at start when the Stripe driver
// is on; a deployment without Stripe does not need prices.
func (c *Catalog) RequireStripePrices() error {
	var errs []error
	for _, name := range c.Names() {
		if name == c.defaultPlan || name == c.restrictedPlan {
			continue
		}
		if c.plans[name].Prices[IntervalMonthly] == "" {
			errs = append(errs, fmt.Errorf("plan %q has no stripe_prices.monthly in plans.yaml", name))
		}
	}
	return errors.Join(errs...)
}

// PlanForPrice returns the plan a Stripe Price ID belongs to.
func (c *Catalog) PlanForPrice(priceID string) (string, bool) {
	if priceID == "" {
		return "", false
	}
	for name, candidate := range c.plans {
		if candidate.UsagePrice == priceID {
			return name, true
		}
		for _, id := range candidate.Prices {
			if id == priceID {
				return name, true
			}
		}
	}
	return "", false
}

// Purchasable reports whether the plan can be bought: it has a monthly
// Stripe Price ID.
func (c *Catalog) Purchasable(name string) bool {
	return c.plans[name].Prices[IntervalMonthly] != ""
}

func validate(name string, limits Limits) error {
	if name == "" || len(name) > model.MaxPlanNameLen {
		return fmt.Errorf("plan: name %q must be 1 to %d characters", name, model.MaxPlanNameLen)
	}
	switch {
	case limits.DailySends <= 0:
		return fmt.Errorf("plan %q: daily_sends must be positive", name)
	case limits.Mailboxes <= 0:
		return fmt.Errorf("plan %q: mailboxes must be positive", name)
	case limits.StorageBytes <= 0:
		return fmt.Errorf("plan %q: storage_bytes must be positive", name)
	case limits.MCPHourlyBudget <= 0:
		return fmt.Errorf("plan %q: mcp_hourly_budget must be positive", name)
	case limits.MaxBodyRetentionDays < 0 || limits.MaxBodyRetentionDays > model.MaxBodyRetentionDays:
		return fmt.Errorf("plan %q: max_body_retention_days must be between 0 and %d", name, model.MaxBodyRetentionDays)
	}
	return nil
}

// Lookup returns the plan called name. Errors: model.ErrInvalid for an
// unknown plan.
func (c *Catalog) Lookup(name string) (Plan, error) {
	p, ok := c.plans[name]
	if !ok {
		return Plan{}, model.Invalid("plan", "unknown plan "+name)
	}
	return p, nil
}

// Names returns the plan names, sorted.
func (c *Catalog) Names() []string {
	names := make([]string, 0, len(c.plans))
	for name := range c.plans {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// DefaultName is the plan of a new organization.
func (c *Catalog) DefaultName() string { return c.defaultPlan }

// RestrictedName is the plan of an organization that stopped paying.
func (c *Catalog) RestrictedName() string { return c.restrictedPlan }

// For returns the plan that governs org. An organization with no plan (one
// created before plans existed) keeps its own DailySendQuota and the
// default plan's other limits, so nothing changes for it until staff assign a
// plan. A plan the catalog no longer knows is treated the same way and
// reported by ok=false so callers can count it.
func (c *Catalog) For(org model.Organization) (p Plan, ok bool) {
	if found, exists := c.plans[org.Plan]; exists && org.Plan != "" {
		return found, true
	}
	legacy := c.plans[c.defaultPlan]
	legacy.Name = ""
	legacy.DailySends = org.DailySendQuota
	return legacy, org.Plan == ""
}
