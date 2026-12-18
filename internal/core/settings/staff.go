package settings

import (
	"context"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Staff is the platform staff member making a change. AdminService is
// called with the admin service token, so until the platform_staff table of
// ADR-026 exists every call acts as StaffAdmin; ID names the operator and
// goes to the audit log.
type Staff struct {
	// ID is the operator's identifier (not an email address).
	ID string
	// Role is the staff role.
	Role StaffRole
}

func (a Staff) validate() error {
	if !model.ValidSettingActor(a.ID) {
		return model.Invalid("staff_id", "must be 1 to 64 identifier characters")
	}
	if !a.Role.Valid() {
		return model.ErrPermissionDenied
	}
	return nil
}

// StaffView is a setting as staff see it for one organization.
type StaffView struct {
	Effective
	// OrgValue is the organization's own value, nil when it has none.
	OrgValue any
	// StoredOverride is the override row, expired or not; nil when there is
	// none. Effective.Override is set only while it applies.
	StoredOverride *model.SettingOverride
	// Expired reports that StoredOverride no longer applies.
	Expired bool
}

// OverrideInput is a staff override of one setting of one organization.
type OverrideInput struct {
	// OrgID is the organization.
	OrgID model.OrgID
	// Key is the catalog key.
	Key string
	// Value is the overriding value; it may exceed the plan.
	Value any
	// Reason and Ticket are required.
	Reason, Ticket string
	// ExpiresAt ends the override; the zero time means it does not expire.
	ExpiresAt time.Time
	// RequestID correlates the audit event.
	RequestID string
}

func (s *Service) staffSetting(staff Staff, key string, write bool) (*Setting, error) {
	if err := staff.validate(); err != nil {
		return nil, err
	}
	setting, ok := s.reg.Lookup(key)
	if !ok {
		return nil, fmt.Errorf("settings: %w", model.ErrNotFound)
	}
	if write && !setting.StaffMayChange(staff.Role) {
		return nil, model.ErrPermissionDenied
	}
	return setting, nil
}

func (s *Service) staffView(setting *Setting, org model.Organization, snapshot orgSnapshot, platform platformSnapshot) StaffView {
	view := StaffView{Effective: s.resolve(setting, org, snapshot, platform)}
	if text, ok := snapshot.values[setting.Key]; ok {
		view.OrgValue = decodeOrNil(setting, text)
	}
	if override, ok := snapshot.overrides[setting.Key]; ok {
		view.StoredOverride = &override
		view.Expired = !override.Active(s.d.Clock.Now())
	}
	return view
}

// fresh loads the stored layers without the cache: staff must see what is
// stored now.
func (s *Service) fresh(ctx context.Context, orgID model.OrgID) (orgSnapshot, platformSnapshot, error) {
	now := s.d.Clock.Now()
	snapshot, err := s.loadOrg(ctx, orgID, now)
	if err != nil {
		return orgSnapshot{}, platformSnapshot{}, err
	}
	platform, err := s.loadPlatform(ctx, now)
	return snapshot, platform, err
}

// StaffSettings returns the effective values of one organization's
// settings with their source and any override, for every staff role. key
// limits the answer to one setting. Errors: ErrNotFound (organization or
// key), ErrInvalid.
func (s *Service) StaffSettings(ctx context.Context, staff Staff, orgID model.OrgID, key string) ([]StaffView, error) {
	if err := staff.validate(); err != nil {
		return nil, err
	}
	settings := s.reg.All()
	if key != "" {
		setting, ok := s.reg.Lookup(key)
		if !ok {
			return nil, fmt.Errorf("settings: %w", model.ErrNotFound)
		}
		settings = []*Setting{setting}
	}
	org, err := s.d.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("settings: get organization: %w", err)
	}
	snapshot, platform, err := s.fresh(ctx, orgID)
	if err != nil {
		return nil, err
	}
	views := make([]StaffView, len(settings))
	for i, setting := range settings {
		views[i] = s.staffView(setting, org, snapshot, platform)
	}
	return views, nil
}

// SetOverride makes a staff override of one organization's setting. The
// value may exceed the plan but stays inside the setting's own range; the
// staff role must be one the setting allows. The change is audited in the
// organization's log with the staff actor type. Errors: ErrPermissionDenied,
// ErrNotFound, ErrInvalid (type, reason, ticket, expiry, a platform-scoped
// setting), a SETTING_OUT_OF_RANGE rejection.
func (s *Service) SetOverride(ctx context.Context, staff Staff, in OverrideInput) (StaffView, error) {
	setting, err := s.staffSetting(staff, in.Key, true)
	if err != nil {
		return StaffView{}, err
	}
	if setting.Scope == ScopePlatform {
		return StaffView{}, model.Invalid("key", setting.Key+" is a platform setting; set its platform value instead")
	}
	value, err := parseValue(setting, in.Value)
	if err != nil {
		return StaffView{}, err
	}
	if !setting.Contains(setting.FullRange(), value) {
		return StaffView{}, outOfRange(setting, setting.FullRange())
	}
	now := s.d.Clock.Now()
	if !in.ExpiresAt.IsZero() && (!in.ExpiresAt.After(now) || in.ExpiresAt.After(now.Add(model.MaxSettingOverrideHorizon))) {
		return StaffView{}, model.Invalid("expires_at", "must be in the future and within a year")
	}
	override := model.SettingOverride{
		Key: setting.Key, Value: setting.Encode(value), Reason: in.Reason, Ticket: in.Ticket,
		ExpiresAt: in.ExpiresAt.UTC(), CreatedBy: staff.ID, CreatedAt: now,
	}
	if err := override.Validate(); err != nil {
		return StaffView{}, fmt.Errorf("settings: %w", err)
	}
	if _, err := s.d.Orgs.GetOrganization(ctx, in.OrgID); err != nil {
		return StaffView{}, fmt.Errorf("settings: get organization: %w", err)
	}
	err = s.d.Tx.InTenantTx(ctx, in.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Settings.PutSettingOverride(ctx, in.OrgID, override); err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		_, err := s.d.Audit.RecordStaff(ctx, tx.Audit, in.OrgID, staff.ID, audit.Entry{
			Action: ActionOverrideSetPrefix + setting.Key, ResultReason: audit.ResultOK, RequestID: in.RequestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return StaffView{}, fmt.Errorf("settings: override %s: %w", setting.Key, err)
	}
	s.cache.invalidateOrg(in.OrgID)
	return s.staffViewOf(ctx, setting, in.OrgID)
}

// ClearOverride removes a staff override; the value falls back to the next
// layer. Reason and ticket are required like for a new override; clearing
// an override that is not there changes and audits nothing.
func (s *Service) ClearOverride(ctx context.Context, staff Staff, orgID model.OrgID, key, reasonText, ticket, requestID string) (StaffView, error) {
	setting, err := s.staffSetting(staff, key, true)
	if err != nil {
		return StaffView{}, err
	}
	// The reason and ticket are validated exactly like on a new override.
	check := model.SettingOverride{Key: key, Value: "0", Reason: reasonText, Ticket: ticket, CreatedBy: staff.ID, CreatedAt: s.d.Clock.Now()}
	if err := check.Validate(); err != nil {
		return StaffView{}, fmt.Errorf("settings: %w", err)
	}
	if _, err := s.d.Orgs.GetOrganization(ctx, orgID); err != nil {
		return StaffView{}, fmt.Errorf("settings: get organization: %w", err)
	}
	err = s.d.Tx.InTenantTx(ctx, orgID, func(ctx context.Context, tx ports.Stores) error {
		removed, err := tx.Settings.DeleteSettingOverride(ctx, orgID, setting.Key)
		if err != nil || !removed {
			return err //nolint:wrapcheck // wrapped below.
		}
		_, err = s.d.Audit.RecordStaff(ctx, tx.Audit, orgID, staff.ID, audit.Entry{
			Action: ActionOverrideClearPrefix + setting.Key, ResultReason: audit.ResultOK, RequestID: requestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return StaffView{}, fmt.Errorf("settings: clear override %s: %w", setting.Key, err)
	}
	s.log.InfoContext(ctx, "setting override cleared", "key", setting.Key, "org_id", string(orgID), "staff_id", staff.ID, "ticket", ticket)
	s.cache.invalidateOrg(orgID)
	return s.staffViewOf(ctx, setting, orgID)
}

func (s *Service) staffViewOf(ctx context.Context, setting *Setting, orgID model.OrgID) (StaffView, error) {
	org, err := s.d.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		return StaffView{}, fmt.Errorf("settings: get organization: %w", err)
	}
	snapshot, platform, err := s.fresh(ctx, orgID)
	if err != nil {
		return StaffView{}, err
	}
	return s.staffView(setting, org, snapshot, platform), nil
}

// PlatformValue is a setting's platform-wide value.
type PlatformValue struct {
	// Setting is the catalog entry.
	Setting *Setting
	// Value is the platform value, or the catalog default when staff set
	// none.
	Value any
	// Set reports whether staff set a platform value.
	Set bool
}

// SetPlatform sets the platform value of a setting, which replaces the
// catalog default for every organization (the plan's value still wins over
// it). A nil value removes it. The change has no organization to audit in:
// it is recorded in platform_settings (who and when) and logged.
// Errors: ErrPermissionDenied, ErrNotFound, ErrInvalid, a
// SETTING_OUT_OF_RANGE rejection.
func (s *Service) SetPlatform(ctx context.Context, staff Staff, key string, raw any) (PlatformValue, error) {
	setting, err := s.staffSetting(staff, key, true)
	if err != nil {
		return PlatformValue{}, err
	}
	if raw == nil {
		if _, err := s.d.Settings.DeletePlatformSetting(ctx, setting.Key); err != nil {
			return PlatformValue{}, fmt.Errorf("settings: clear platform value %s: %w", setting.Key, err)
		}
		s.cache.invalidatePlatform()
		s.log.InfoContext(ctx, "platform setting cleared", "key", setting.Key, "staff_id", staff.ID)
		return PlatformValue{Setting: setting, Value: setting.Default}, nil
	}
	value, err := parseValue(setting, raw)
	if err != nil {
		return PlatformValue{}, err
	}
	if !setting.Contains(setting.FullRange(), value) {
		return PlatformValue{}, outOfRange(setting, setting.FullRange())
	}
	stored := model.PlatformSetting{Key: setting.Key, Value: setting.Encode(value), UpdatedBy: staff.ID, UpdatedAt: s.d.Clock.Now()}
	if err := stored.Validate(); err != nil {
		return PlatformValue{}, fmt.Errorf("settings: %w", err)
	}
	if err := s.d.Settings.PutPlatformSetting(ctx, stored); err != nil {
		return PlatformValue{}, fmt.Errorf("settings: set platform value %s: %w", setting.Key, err)
	}
	s.cache.invalidatePlatform()
	s.log.InfoContext(ctx, "platform setting set", "key", setting.Key, "staff_id", staff.ID)
	return PlatformValue{Setting: setting, Value: value, Set: true}, nil
}
