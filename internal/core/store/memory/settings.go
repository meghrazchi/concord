package memory

import (
	"context"
	"maps"
	"slices"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

var _ ports.SettingsStore = (*view)(nil)

// settingKey identifies one value of one organization.
type settingKey struct {
	org model.OrgID
	key string
}

// settingTables holds organization_settings, setting_overrides and
// platform_settings.
type settingTables struct {
	orgValues map[settingKey]model.OrgSetting
	overrides map[settingKey]model.SettingOverride
	platform  map[string]model.PlatformSetting
}

func newSettingTables() settingTables {
	return settingTables{
		orgValues: map[settingKey]model.OrgSetting{}, overrides: map[settingKey]model.SettingOverride{},
		platform: map[string]model.PlatformSetting{},
	}
}

func (t settingTables) clone() settingTables {
	return settingTables{orgValues: maps.Clone(t.orgValues), overrides: maps.Clone(t.overrides), platform: maps.Clone(t.platform)}
}

// removeOrganization deletes the organization's rows, like ON DELETE CASCADE.
func (t settingTables) removeOrganization(id model.OrgID) {
	deleteWhere(t.orgValues, func(key settingKey, _ model.OrgSetting) bool { return key.org == id })
	deleteWhere(t.overrides, func(key settingKey, _ model.SettingOverride) bool { return key.org == id })
}

// sortedByKey returns the values of rows whose org matches, ordered by key
// and bounded by model.MaxSettingRows.
func sortedByKey[T any](rows map[settingKey]T, org model.OrgID, keyOf func(T) string) []T {
	out := make([]T, 0)
	for key, row := range rows {
		if key.org == org {
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b T) int { return compareStrings(keyOf(a), keyOf(b)) })
	return out[:min(len(out), model.MaxSettingRows)]
}

// ListOrganizationSettings implements ports.SettingsStore.
func (s *view) ListOrganizationSettings(ctx context.Context, orgID model.OrgID) ([]model.OrgSetting, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sortedByKey(s.settings.orgValues, orgID, func(v model.OrgSetting) string { return v.Key }), nil
}

// PutOrganizationSetting implements ports.SettingsStore.
func (s *view) PutOrganizationSetting(ctx context.Context, orgID model.OrgID, value model.OrgSetting) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := value.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	s.settings.orgValues[settingKey{orgID, value.Key}] = value
	return nil
}

// DeleteOrganizationSetting implements ports.SettingsStore.
func (s *view) DeleteOrganizationSetting(ctx context.Context, orgID model.OrgID, key string) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.settings.orgValues[settingKey{orgID, key}]
	delete(s.settings.orgValues, settingKey{orgID, key})
	return existed, nil
}

// ListSettingOverrides implements ports.SettingsStore.
func (s *view) ListSettingOverrides(ctx context.Context, orgID model.OrgID) ([]model.SettingOverride, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sortedByKey(s.settings.overrides, orgID, func(v model.SettingOverride) string { return v.Key }), nil
}

// PutSettingOverride implements ports.SettingsStore.
func (s *view) PutSettingOverride(ctx context.Context, orgID model.OrgID, override model.SettingOverride) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := override.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	s.settings.overrides[settingKey{orgID, override.Key}] = override
	return nil
}

// DeleteSettingOverride implements ports.SettingsStore.
func (s *view) DeleteSettingOverride(ctx context.Context, orgID model.OrgID, key string) (bool, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.settings.overrides[settingKey{orgID, key}]
	delete(s.settings.overrides, settingKey{orgID, key})
	return existed, nil
}

// ListPlatformSettings implements ports.SettingsStore.
func (s *view) ListPlatformSettings(ctx context.Context) ([]model.PlatformSetting, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]model.PlatformSetting, 0, len(s.settings.platform))
	for _, value := range s.settings.platform {
		out = append(out, value)
	}
	slices.SortFunc(out, func(a, b model.PlatformSetting) int { return compareStrings(a.Key, b.Key) })
	return out[:min(len(out), model.MaxSettingRows)], nil
}

// PutPlatformSetting implements ports.SettingsStore.
func (s *view) PutPlatformSetting(ctx context.Context, value model.PlatformSetting) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := value.Validate(); err != nil {
		return err //nolint:wrapcheck // names the field
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings.platform[value.Key] = value
	return nil
}

// DeletePlatformSetting implements ports.SettingsStore.
func (s *view) DeletePlatformSetting(ctx context.Context, key string) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, existed := s.settings.platform[key]
	delete(s.settings.platform, key)
	return existed, nil
}
