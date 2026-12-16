// Package settings is the settings catalog of the Mail Core (ADR-032): a
// typed registry of every per-tenant setting, the layered resolution of an
// organization's effective value, and the SettingsService use cases that
// read and change it.
//
// A setting is registered once (Registry) with its key, category, type,
// default, allowed range, scope and the roles that may change it. The value
// an organization gets is resolved in this order, later layers winning
// (Resolve):
//
//  1. the platform default: the registry default, replaced by the platform
//     value staff set (AdminService.SetPlatformSetting);
//  2. the plan's value (internal/core/plan);
//  3. the organization's own value, only while it is inside the range the
//     plan allows (a value outside it is refused when set, and ignored when
//     a plan change later leaves it outside);
//  4. a staff override, which may exceed the plan, carries a reason and a
//     ticket, and stops applying at its optional expiry.
//
// Resolution reports the layer the value came from (default, plan,
// organization or override).
//
// Hard rules are not settings (ADR-032 point 3). The policy gates, unsubscribe
// handling, suppression and tenant isolation cannot be switched off by any
// setting: the registry only holds numeric thresholds for the gates it
// names, and the policy package reads nothing else from it (see the tests
// TestNoSettingCanDisableAPolicyGate and TestPolicyReadsOnlyLimitsFromTheCatalog).
//
// The domain scope of ADR-032 is not built: no per-domain value is stored,
// so the registry knows the platform, plan and organization scopes only.
// A setting that becomes domain-specific later resolves like an
// organization setting until domain values exist.
package settings
