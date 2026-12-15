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

// Plan is a named set of limits.
type Plan struct {
	// Name is the plan's key in plans.yaml.
	Name string
	// Limits are the plan's limits.
	Limits
}

type file struct {
	Version        int               `yaml:"version"`
	DefaultPlan    string            `yaml:"default_plan"`
	RestrictedPlan string            `yaml:"restricted_plan"`
	Plans          map[string]Limits `yaml:"plans"`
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
	for name, limits := range parsed.Plans {
		if err := validate(name, limits); err != nil {
			errs = append(errs, err)
			continue
		}
		catalog.plans[name] = Plan{Name: name, Limits: limits}
	}
	for field, name := range map[string]string{"default_plan": parsed.DefaultPlan, "restricted_plan": parsed.RestrictedPlan} {
		if _, ok := catalog.plans[name]; !ok {
			errs = append(errs, fmt.Errorf("plan: %s %q is not a plan", field, name))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return catalog, nil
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
