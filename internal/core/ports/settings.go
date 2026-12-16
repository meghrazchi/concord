package ports

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// SettingsStore persists the settings catalog's values (ADR-032): an
// organization's own values and the staff overrides of its settings, both
// tenant tables, and the platform values staff set for everyone, which are
// not tenant data. The catalog (internal/core/settings) decides what a value
// means; the store keeps canonical text and never interprets it. The
// contract suite is porttest.RunSettingsStoreSuite.
//
// Every list is bounded by model.MaxSettingRows and ordered by key.
type SettingsStore interface {
	// ListOrganizationSettings returns orgID's own values.
	ListOrganizationSettings(ctx context.Context, orgID model.OrgID) ([]model.OrgSetting, error)
	// PutOrganizationSetting stores or replaces orgID's value of s.Key.
	// Errors: ErrInvalid; ErrNotFound for an unknown organization.
	PutOrganizationSetting(ctx context.Context, orgID model.OrgID, s model.OrgSetting) error
	// DeleteOrganizationSetting removes orgID's value of key and reports
	// whether there was one.
	DeleteOrganizationSetting(ctx context.Context, orgID model.OrgID, key string) (bool, error)

	// ListSettingOverrides returns orgID's staff overrides, expired ones
	// included (the catalog ignores them).
	ListSettingOverrides(ctx context.Context, orgID model.OrgID) ([]model.SettingOverride, error)
	// PutSettingOverride stores or replaces the override of o.Key. Errors:
	// ErrInvalid; ErrNotFound for an unknown organization.
	PutSettingOverride(ctx context.Context, orgID model.OrgID, o model.SettingOverride) error
	// DeleteSettingOverride removes the override of key and reports whether
	// there was one.
	DeleteSettingOverride(ctx context.Context, orgID model.OrgID, key string) (bool, error)

	// ListPlatformSettings returns the platform values.
	ListPlatformSettings(ctx context.Context) ([]model.PlatformSetting, error)
	// PutPlatformSetting stores or replaces the platform value of s.Key.
	PutPlatformSetting(ctx context.Context, s model.PlatformSetting) error
	// DeletePlatformSetting removes the platform value of key (the catalog
	// default applies again) and reports whether there was one.
	DeletePlatformSetting(ctx context.Context, key string) (bool, error)
}
