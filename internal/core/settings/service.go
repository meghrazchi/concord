package settings

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Audit actions recorded by the service; the key is appended.
const (
	ActionUpdatePrefix        = "setting.update."
	ActionResetPrefix         = "setting.reset."
	ActionOverrideSetPrefix   = "setting.override_set."
	ActionOverrideClearPrefix = "setting.override_clear."
)

// Deps are the service's dependencies. Settings, Orgs, Tx, Audit and Clock
// are required.
type Deps struct {
	// Settings reads and writes the stored values.
	Settings ports.SettingsStore
	// Orgs reads the organization row (its plan and legacy quota).
	Orgs ports.OrganizationStore
	// Tx runs a change and its audit event atomically.
	Tx ports.Transactor
	// Audit records every change.
	Audit *audit.Recorder
	// Clock decides whether an override has expired.
	Clock ports.Clock
	// Registry is the catalog; nil means Default().
	Registry *Registry
	// Plans supplies the plan layer; nil means no organization has a plan
	// and the legacy values apply.
	Plans *plan.Catalog
	// UnplannedDefaults gives, by key, the value of an organization that has
	// no plan, for a limit that used to come from the environment (the MCP
	// hourly budget). Without an entry the platform default applies.
	UnplannedDefaults map[string]int64
	// CacheTTL is how long resolved inputs are kept per organization; zero
	// means DefaultCacheTTL.
	CacheTTL time.Duration
	// Logger receives platform changes; optional.
	Logger *slog.Logger
}

// Service resolves and changes settings.
type Service struct {
	d     Deps
	reg   *Registry
	cache *cache
	log   *slog.Logger
}

// New returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Settings == nil || deps.Orgs == nil || deps.Tx == nil || deps.Audit == nil || deps.Clock == nil {
		return nil, errors.New("settings: Settings, Orgs, Tx, Audit and Clock are required")
	}
	registry := deps.Registry
	if registry == nil {
		var err error
		if registry, err = Default(); err != nil {
			return nil, err
		}
	}
	ttl := deps.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Service{d: deps, reg: registry, cache: newCache(ttl), log: logger}, nil
}

// InvalidateOrg drops the organization's cached stored layers on this
// replica (organization.Invalidator). A plan change calls it so the next
// resolution reloads at once instead of waiting for the TTL; the plan layer
// itself is read from the organization row and needs no invalidation.
func (s *Service) InvalidateOrg(_ context.Context, orgID model.OrgID) { s.cache.invalidateOrg(orgID) }

// Registry returns the catalog the service resolves against.
func (s *Service) Registry() *Registry { return s.reg }

// Effective resolves one setting for org. It is the read of the policy
// gates on the send path: org is the row the gate already holds, so the
// plan layer costs nothing, and the stored layers come from the per-replica
// cache. Errors: ErrNotFound for an unregistered key, ErrUnavailable when
// the stores fail.
func (s *Service) Effective(ctx context.Context, org model.Organization, key string) (Effective, error) {
	setting, ok := s.reg.Lookup(key)
	if !ok {
		return Effective{}, fmt.Errorf("settings: %q is not registered: %w", key, model.ErrNotFound)
	}
	snapshot, platform, err := s.inputs(ctx, org.ID)
	if err != nil {
		return Effective{}, err
	}
	return s.resolve(setting, org, snapshot, platform), nil
}

// ForPlan resolves one setting for a plan alone: the platform value over the
// default, then the plan's own value, with no organization or override. The
// billing sync uses it to turn the catalog into one provider configuration
// per plan. Errors: ErrNotFound for an unregistered key, ErrUnavailable when
// the platform values cannot be read.
func (s *Service) ForPlan(ctx context.Context, key string, forPlan plan.Plan) (Effective, error) {
	setting, ok := s.reg.Lookup(key)
	if !ok {
		return Effective{}, fmt.Errorf("settings: %q is not registered: %w", key, model.ErrNotFound)
	}
	platform, err := s.loadPlatform(ctx, s.d.Clock.Now())
	if err != nil {
		return Effective{}, err
	}
	layers := Layers{PlanName: forPlan.Name}
	if setting.PlanList != nil {
		layers.Plan = planListValue(setting.PlanList(forPlan))
	} else if setting.PlanLimit != nil {
		layers.Plan = setting.PlanLimit(forPlan.Limits)
	}
	if text, found := platform.values[setting.Key]; found {
		layers.Platform = decodeOrNil(setting, text)
	}
	return Resolve(setting, layers), nil
}

// Bool resolves the bool setting key for organization orgID. Errors:
// ErrNotFound for an unregistered key or organization, ErrInvalid when the
// setting is not a bool, ErrUnavailable when the stores fail.
func (s *Service) Bool(ctx context.Context, orgID model.OrgID, key string) (bool, error) {
	org, err := s.d.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		return false, fmt.Errorf("settings: get organization: %w", err)
	}
	effective, err := s.Effective(ctx, org, key)
	if err != nil {
		return false, err
	}
	value, ok := effective.Value.(bool)
	if !ok {
		return false, fmt.Errorf("settings: %q is not a bool: %w", key, model.ErrInvalid)
	}
	return value, nil
}

// inputs returns the stored layers of org and the platform values.
func (s *Service) inputs(ctx context.Context, orgID model.OrgID) (orgSnapshot, platformSnapshot, error) {
	now := s.d.Clock.Now()
	snapshot, ok := s.cache.org(orgID, now)
	platform, platformOK := s.cache.platformSnapshot(now)
	if ok && platformOK {
		return snapshot, platform, nil
	}
	started := s.cache.generation.Load()
	if !ok {
		var err error
		if snapshot, err = s.loadOrg(ctx, orgID, now); err != nil {
			return orgSnapshot{}, platformSnapshot{}, err
		}
		s.cache.putOrg(orgID, snapshot, started)
	}
	if !platformOK {
		var err error
		if platform, err = s.loadPlatform(ctx, now); err != nil {
			return orgSnapshot{}, platformSnapshot{}, err
		}
		s.cache.putPlatform(platform, started)
	}
	return snapshot, platform, nil
}

func (s *Service) loadOrg(ctx context.Context, orgID model.OrgID, now time.Time) (orgSnapshot, error) {
	snapshot := orgSnapshot{values: map[string]string{}, overrides: map[string]model.SettingOverride{}, loadedAt: now}
	err := s.d.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		values, err := tx.Settings.ListOrganizationSettings(ctx, orgID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		overrides, err := tx.Settings.ListSettingOverrides(ctx, orgID)
		if err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		for _, value := range values {
			snapshot.values[value.Key] = value.Value
		}
		for index := range overrides {
			snapshot.overrides[overrides[index].Key] = overrides[index]
		}
		return nil
	})
	if err != nil {
		return orgSnapshot{}, fmt.Errorf("settings: load organization values: %w", err)
	}
	return snapshot, nil
}

func (s *Service) loadPlatform(ctx context.Context, now time.Time) (platformSnapshot, error) {
	values, err := s.d.Settings.ListPlatformSettings(ctx)
	if err != nil {
		return platformSnapshot{}, fmt.Errorf("settings: load platform values: %w", err)
	}
	snapshot := platformSnapshot{values: make(map[string]string, len(values)), loadedAt: now}
	for _, value := range values {
		snapshot.values[value.Key] = value.Value
	}
	return snapshot, nil
}

// resolve builds the layers of one setting and resolves it. A stored value
// that no longer parses is ignored (Resolve skips what is out of range).
func (s *Service) resolve(setting *Setting, org model.Organization, snapshot orgSnapshot, platform platformSnapshot) Effective {
	layers := Layers{}
	layers.Plan, layers.PlanName = s.planValue(setting, org)
	if text, ok := platform.values[setting.Key]; ok {
		layers.Platform = decodeOrNil(setting, text)
	}
	if text, ok := snapshot.values[setting.Key]; ok {
		layers.Organization = decodeOrNil(setting, text)
	}
	if override, ok := snapshot.overrides[setting.Key]; ok && override.Active(s.d.Clock.Now()) {
		layers.Override, layers.OverrideValue = &override, decodeOrNil(setting, override.Value)
	}
	return Resolve(setting, layers)
}

func decodeOrNil(setting *Setting, text string) any {
	value, err := setting.Decode(text)
	if err != nil {
		return nil
	}
	return value
}

// planValue is the plan layer of one setting: the plan's limit, or for an
// organization with no plan (or one the catalog no longer knows) the limit
// it had before plans existed (ADR-027 addendum), which is the
// organization's own daily quota or the environment default.
func (s *Service) planValue(setting *Setting, org model.Organization) (value any, planName string) {
	if setting.PlanLimit == nil && setting.PlanList == nil {
		return nil, ""
	}
	if s.d.Plans != nil {
		if resolved, _ := s.d.Plans.For(org); resolved.Name != "" {
			if setting.PlanList != nil {
				return planListValue(setting.PlanList(resolved)), resolved.Name
			}
			return setting.PlanLimit(resolved.Limits), resolved.Name
		}
	}
	if setting.Unplanned != nil {
		if legacy, ok := setting.Unplanned(org); ok {
			return legacy, ""
		}
	}
	if legacy, ok := s.d.UnplannedDefaults[setting.Key]; ok {
		return legacy, ""
	}
	return nil, ""
}

// planListValue is the plan layer of an enum list: nil when the plan holds
// no list, so the platform value stays in force.
func planListValue(list []string) any {
	if len(list) == 0 {
		return nil
	}
	return list
}

// outOfRange is the SETTING_OUT_OF_RANGE refusal; its details carry the
// range.
func outOfRange(setting *Setting, valueRange Range) error {
	metadata := map[string]string{"key": setting.Key}
	phrase := "the allowed range"
	switch setting.Type {
	case TypeInt, TypeDuration:
		metadata["min"], metadata["max"] = setting.Encode(valueRange.Min), setting.Encode(valueRange.Max)
		phrase = "between " + metadata["min"] + " and " + metadata["max"]
	case TypeEnum:
		metadata["allowed"] = fmt.Sprint(valueRange.Allowed)
		phrase = "one of " + metadata["allowed"]
	case TypeEnumList:
		metadata["allowed"] = fmt.Sprint(valueRange.Allowed)
		phrase = "a list of values from " + metadata["allowed"]
	case TypeString:
		metadata["max_length"] = strconv.Itoa(valueRange.MaxLen)
		phrase = "at most " + metadata["max_length"] + " characters"
	case TypeBool:
	}
	return &model.RejectionError{
		Reason:   reason.SettingOutOfRange,
		Message:  "the value of " + setting.Key + " must be " + phrase,
		Metadata: metadata,
	}
}

// notEditable is the SETTING_NOT_EDITABLE refusal; its details carry the
// source of the value in force.
func notEditable(setting *Setting, source Source, why string) error {
	return &model.RejectionError{
		Reason:   reason.SettingNotEditable,
		Message:  why,
		Metadata: map[string]string{"key": setting.Key, "source": string(source)},
	}
}

// parseValue parses raw for setting; a wrong type is ErrInvalid naming the
// value field.
func parseValue(setting *Setting, raw any) (any, error) {
	value, err := setting.Parse(raw)
	if err != nil {
		return nil, model.Invalid("value", err.Error())
	}
	return value, nil
}
