//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr.
package postgres

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var _ ports.SettingsStore = (*view)(nil)

// ListOrganizationSettings implements ports.SettingsStore.
func (v *view) ListOrganizationSettings(ctx context.Context, orgID model.OrgID) ([]model.OrgSetting, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.OrganizationSetting
	err = v.tenantCall(ctx, "list organization settings", orgID, false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListOrganizationSettings(ctx, storedb.ListOrganizationSettingsParams{OrgID: org, RowLimit: model.MaxSettingRows})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.OrgSetting, len(rows))
	for i := range rows {
		out[i] = model.OrgSetting{Key: rows[i].Key, Value: rows[i].Value, UpdatedBy: rows[i].UpdatedBy, UpdatedAt: utc(rows[i].UpdatedAt)}
	}
	return out, nil
}

// PutOrganizationSetting implements ports.SettingsStore. An organization
// that does not exist fails the foreign key and is reported as not found.
func (v *view) PutOrganizationSetting(ctx context.Context, orgID model.OrgID, value model.OrgSetting) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	if err := value.Validate(); err != nil {
		return err
	}
	return v.tenantCall(ctx, "put organization setting", orgID, true, func(q *storedb.Queries) error {
		return q.PutOrganizationSetting(ctx, storedb.PutOrganizationSettingParams{
			OrgID: org, Key: value.Key, Value: value.Value, UpdatedBy: value.UpdatedBy, UpdatedAt: value.UpdatedAt,
		})
	})
}

// DeleteOrganizationSetting implements ports.SettingsStore.
func (v *view) DeleteOrganizationSetting(ctx context.Context, orgID model.OrgID, key string) (bool, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	var removed int64
	err = v.tenantCall(ctx, "delete organization setting", orgID, true, func(q *storedb.Queries) error {
		var err error
		removed, err = q.DeleteOrganizationSetting(ctx, storedb.DeleteOrganizationSettingParams{OrgID: org, Key: key})
		return err
	})
	return removed > 0, err
}

// ListSettingOverrides implements ports.SettingsStore.
func (v *view) ListSettingOverrides(ctx context.Context, orgID model.OrgID) ([]model.SettingOverride, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return nil, err
	}
	var rows []storedb.SettingOverride
	err = v.tenantCall(ctx, "list setting overrides", orgID, false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListSettingOverrides(ctx, storedb.ListSettingOverridesParams{OrgID: org, RowLimit: model.MaxSettingRows})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.SettingOverride, len(rows))
	for i := range rows {
		row := &rows[i]
		out[i] = model.SettingOverride{
			Key: row.Key, Value: row.Value, Reason: row.Reason, Ticket: row.Ticket, ExpiresAt: optionalTime(row.ExpiresAt),
			CreatedBy: row.CreatedBy, CreatedAt: utc(row.CreatedAt),
		}
	}
	return out, nil
}

// PutSettingOverride implements ports.SettingsStore.
func (v *view) PutSettingOverride(ctx context.Context, orgID model.OrgID, override model.SettingOverride) error {
	org, err := orgUUID(orgID)
	if err != nil {
		return err
	}
	if err := override.Validate(); err != nil {
		return err
	}
	return v.tenantCall(ctx, "put setting override", orgID, true, func(q *storedb.Queries) error {
		return q.PutSettingOverride(ctx, storedb.PutSettingOverrideParams{
			OrgID: org, Key: override.Key, Value: override.Value, Reason: override.Reason, Ticket: override.Ticket,
			ExpiresAt: nullTime(override.ExpiresAt), CreatedBy: override.CreatedBy, CreatedAt: override.CreatedAt,
		})
	})
}

// DeleteSettingOverride implements ports.SettingsStore.
func (v *view) DeleteSettingOverride(ctx context.Context, orgID model.OrgID, key string) (bool, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return false, err
	}
	var removed int64
	err = v.tenantCall(ctx, "delete setting override", orgID, true, func(q *storedb.Queries) error {
		var err error
		removed, err = q.DeleteSettingOverride(ctx, storedb.DeleteSettingOverrideParams{OrgID: org, Key: key})
		return err
	})
	return removed > 0, err
}

// ListPlatformSettings implements ports.SettingsStore through the SECURITY
// DEFINER concord_list_platform_settings (concord_app holds no grant on
// platform_settings).
func (v *view) ListPlatformSettings(ctx context.Context) ([]model.PlatformSetting, error) {
	var rows []storedb.ListPlatformSettingsRow
	err := v.platformCall(ctx, "list platform settings", false, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ListPlatformSettings(ctx, model.MaxSettingRows)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.PlatformSetting, len(rows))
	for i := range rows {
		out[i] = model.PlatformSetting{Key: rows[i].Key, Value: rows[i].Value, UpdatedBy: rows[i].UpdatedBy, UpdatedAt: utc(rows[i].UpdatedAt)}
	}
	return out, nil
}

// PutPlatformSetting implements ports.SettingsStore.
func (v *view) PutPlatformSetting(ctx context.Context, value model.PlatformSetting) error {
	if err := value.Validate(); err != nil {
		return err
	}
	return v.platformCall(ctx, "put platform setting", true, func(q *storedb.Queries) error {
		return q.PutPlatformSetting(ctx, storedb.PutPlatformSettingParams{
			Key: value.Key, Value: value.Value, UpdatedBy: value.UpdatedBy, UpdatedAt: value.UpdatedAt,
		})
	})
}

// DeletePlatformSetting implements ports.SettingsStore.
func (v *view) DeletePlatformSetting(ctx context.Context, key string) (bool, error) {
	var removed bool
	err := v.platformCall(ctx, "delete platform setting", true, func(q *storedb.Queries) error {
		var err error
		removed, err = q.DeletePlatformSetting(ctx, key)
		return err
	})
	return removed, err
}
