// Package plan holds Concord's plans (ADR-027): named sets of limits that
// ship with the core as plans.yaml. The quota gate and GetPlanLimits read
// them through a Catalog; an organization selects one by name
// (model.Organization.Plan). Plans are code, so changing a limit is a pull
// request and every replica agrees on it.
package plan

import (
	"bytes"
	"cmp"
	_ "embed" // plans.yaml ships inside the binary.
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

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

// Billing holds what a plan costs (ADR-027 addendum 2026-12-16, prices by
// lookup key): amounts, not provider IDs, so plans.yaml stays the source of
// both limits and prices and the provider is only a mapping. The free and
// the restricted plans have none.
type Billing struct {
	// PricesCents maps a billing interval (monthly, yearly) to the price in
	// the smallest unit of the catalog currency (cents for usd).
	PricesCents map[string]int64 `yaml:"prices_cents"`
	// MeteredUsage adds a metered usage price at a unit price of zero: usage
	// is reported to the provider, never charged (there is no overage).
	MeteredUsage bool `yaml:"metered_usage"`
}

const (
	// DefaultCurrency is the catalog currency when plans.yaml names none.
	DefaultCurrency = "usd"
	// maxPriceCents is Stripe's largest unit amount (99,999,999).
	maxPriceCents = 99_999_999
	// maxPriceVersion bounds price_version so a lookup key stays short.
	maxPriceVersion = 999
	// UsagePriceKind is the interval slot of a plan's metered usage price in
	// a lookup key.
	UsagePriceKind = "usage"
	// ProductIDPrefix starts the provider product of every plan.
	ProductIDPrefix = "concord_"
)

var (
	currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)
	// planKeyPattern is what a plan name may hold to be part of a lookup key
	// and a product ID.
	planKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// LookupKeyPattern is the shape of every lookup key the catalog derives:
	// concord_<plan>_<monthly|yearly|usage>_v<version>.
	LookupKeyPattern = regexp.MustCompile(`^concord_[a-z][a-z0-9-]{0,31}_(monthly|yearly|usage)_v[1-9][0-9]{0,2}$`)
)

// ProductID is the provider product that holds the prices of a plan. It is
// stable, so the provider's events name the plan by it whatever price a
// subscription holds.
func ProductID(planName string) string { return ProductIDPrefix + planName }

// Plan is a named set of limits.
type Plan struct {
	// Name is the plan's key in plans.yaml.
	Name string
	// Limits are the plan's limits.
	Limits
	// Billing is what the plan costs.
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
	Version        int    `yaml:"version"`
	DefaultPlan    string `yaml:"default_plan"`
	RestrictedPlan string `yaml:"restricted_plan"`
	// Currency is the lower-case ISO 4217 code of every price; usd when
	// omitted.
	Currency string `yaml:"currency"`
	// PriceVersion is the version in every lookup key; 1 when omitted. It is
	// bumped only when a price changes in a way a provider cannot edit
	// (currency, interval), never for a new amount.
	PriceVersion int              `yaml:"price_version"`
	Plans        map[string]entry `yaml:"plans"`
}

// Catalog is an immutable set of plans.
type Catalog struct {
	plans          map[string]Plan
	defaultPlan    string
	restrictedPlan string
	currency       string
	priceVersion   int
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
	catalog := &Catalog{
		plans: make(map[string]Plan, len(parsed.Plans)), defaultPlan: parsed.DefaultPlan, restrictedPlan: parsed.RestrictedPlan,
		currency: cmp.Or(parsed.Currency, DefaultCurrency), priceVersion: cmp.Or(parsed.PriceVersion, 1),
	}
	var errs []error
	if !currencyPattern.MatchString(catalog.currency) {
		errs = append(errs, fmt.Errorf("plan: currency %q must be a lower-case ISO 4217 code", catalog.currency))
	}
	if catalog.priceVersion < 1 || catalog.priceVersion > maxPriceVersion {
		errs = append(errs, fmt.Errorf("plan: price_version must be between 1 and %d", maxPriceVersion))
	}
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

// validateBilling checks one plan's prices and payment methods.
func validateBilling(name string, planEntry entry) error {
	hasPrices := len(planEntry.PricesCents) > 0
	if hasPrices && !planKeyPattern.MatchString(name) {
		return fmt.Errorf("plan %q: a plan with prices needs a name of lower-case letters, digits and hyphens (it is part of the lookup key)", name)
	}
	if planEntry.MeteredUsage && !hasPrices {
		return fmt.Errorf("plan %q: metered_usage needs prices_cents", name)
	}
	for interval, cents := range planEntry.PricesCents {
		if interval != IntervalMonthly && interval != IntervalYearly {
			return fmt.Errorf("plan %q: prices_cents has the unknown interval %q (monthly, yearly)", name, interval)
		}
		if cents <= 0 || cents > maxPriceCents {
			return fmt.Errorf("plan %q: prices_cents.%s must be between 1 and %d", name, interval, maxPriceCents)
		}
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
// carry no prices (they are not bought), and every derived lookup key has
// the expected shape.
func (c *Catalog) validatePrices(parsed file) []error {
	var errs []error
	names := make([]string, 0, len(parsed.Plans))
	for name := range parsed.Plans {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		priced := parsed.Plans[name]
		if (len(priced.PricesCents) > 0 || priced.MeteredUsage) && (name == parsed.DefaultPlan || name == parsed.RestrictedPlan) {
			errs = append(errs, fmt.Errorf("plan %q: the default and the restricted plan are not bought, so they carry no prices", name))
		}
		for _, key := range c.lookupKeysOf(name) {
			if !LookupKeyPattern.MatchString(key) {
				errs = append(errs, fmt.Errorf("plan %q: the lookup key %q does not match %s", name, key, LookupKeyPattern))
			}
		}
	}
	return errs
}

// lookupKeysOf lists every lookup key of a plan (unvalidated plans give
// none).
func (c *Catalog) lookupKeysOf(name string) []string {
	found, ok := c.plans[name]
	if !ok {
		return nil
	}
	var keys []string
	for _, interval := range []string{IntervalMonthly, IntervalYearly} {
		if found.PricesCents[interval] > 0 {
			keys = append(keys, c.PriceLookupKey(name, interval))
		}
	}
	if found.MeteredUsage {
		keys = append(keys, c.PriceLookupKey(name, UsagePriceKind))
	}
	return keys
}

// Currency is the lower-case ISO 4217 code of every price.
func (c *Catalog) Currency() string { return c.currency }

// PriceLookupKey is the provider lookup key of a plan's price:
// concord_<plan>_<monthly|yearly|usage>_v<price_version>. The provider
// resolves it to the price that is current, so the code holds no price ID.
func (c *Catalog) PriceLookupKey(planName, kind string) string {
	return fmt.Sprintf("concord_%s_%s_v%d", planName, kind, c.priceVersion)
}

// RequireStripePrices checks that billing through Stripe can work: every
// plan that is bought (not the default and not the restricted one) has a
// monthly price. The core calls it at start when the Stripe driver is on; a
// deployment without Stripe does not need prices.
func (c *Catalog) RequireStripePrices() error {
	var errs []error
	for _, name := range c.Names() {
		if name == c.defaultPlan || name == c.restrictedPlan {
			continue
		}
		if c.plans[name].PricesCents[IntervalMonthly] == 0 {
			errs = append(errs, fmt.Errorf("plan %q has no prices_cents.monthly in plans.yaml", name))
		}
	}
	return errors.Join(errs...)
}

// PlanForProduct returns the plan a provider product (ProductID) belongs
// to.
func (c *Catalog) PlanForProduct(productID string) (string, bool) {
	name, found := strings.CutPrefix(productID, ProductIDPrefix)
	if !found {
		return "", false
	}
	if _, known := c.plans[name]; !known || len(c.plans[name].PricesCents) == 0 {
		return "", false
	}
	return name, true
}

// Purchasable reports whether the plan can be bought: it has a monthly
// price.
func (c *Catalog) Purchasable(name string) bool {
	return c.plans[name].PricesCents[IntervalMonthly] > 0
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
