package settings

import (
	"context"
	"fmt"
	"sort"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// View is a setting as an organization sees it.
type View struct {
	Effective
	// Editable reports whether the caller may change it now: the catalog
	// lets organizations change it, the caller holds settings:write and no
	// staff override is in force.
	Editable bool
}

// ListQuery selects a page of visible settings.
type ListQuery struct {
	// Category keeps one category; empty keeps all.
	Category string
	// Limit is the page size (1 to MaxPageSize; zero means DefaultPageSize).
	Limit int
	// After is the last key of the previous page.
	After string
}

// Page sizes of List.
const (
	DefaultPageSize = 50
	MaxPageSize     = 100
)

// Page is a page of views.
type Page struct {
	// Items are the settings, ordered by key.
	Items []View
	// NextAfter is the last key to pass as After for the next page; empty
	// at the end.
	NextAfter string
}

// authorize checks that principal is an organization's principal holding scope.
func authorize(principal model.Principal, scope model.Scope) error {
	if principal.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !principal.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

// view builds the organization's view of a setting for principal.
func (s *Service) view(principal model.Principal, setting *Setting, org model.Organization, snapshot orgSnapshot, platform platformSnapshot) View {
	effective := s.resolve(setting, org, snapshot, platform)
	editable := setting.OrgEditable() && principal.HasScope(model.ScopeSettingsWrite) && effective.Override == nil
	return View{Effective: effective, Editable: editable}
}

// visible returns the setting under key when the organization may see it.
func (s *Service) visible(key string) (*Setting, error) {
	setting, ok := s.reg.Lookup(key)
	if !ok || !setting.VisibleToOrg {
		return nil, fmt.Errorf("settings: %w", model.ErrNotFound)
	}
	return setting, nil
}

// List returns the settings the organization may see with their effective
// values (scope settings:read). Errors: ErrUnauthenticated,
// ErrPermissionDenied, ErrInvalid (an unknown category or a bad limit).
func (s *Service) List(ctx context.Context, principal model.Principal, query ListQuery) (Page, error) {
	if err := authorize(principal, model.ScopeSettingsRead); err != nil {
		return Page{}, err
	}
	if query.Limit < 0 || query.Limit > MaxPageSize {
		return Page{}, model.Invalid("limit", fmt.Sprintf("must be between 1 and %d", MaxPageSize))
	}
	limit := query.Limit
	if limit == 0 {
		limit = DefaultPageSize
	}
	if query.Category != "" && !s.hasCategory(query.Category) {
		return Page{}, model.Invalid("category", "is not a settings category")
	}
	org, err := s.d.Orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return Page{}, fmt.Errorf("settings: get organization: %w", err)
	}
	snapshot, platform, err := s.inputs(ctx, principal.OrgID)
	if err != nil {
		return Page{}, err
	}
	var page Page
	for _, key := range s.reg.Keys() {
		setting, _ := s.reg.Lookup(key)
		if !setting.VisibleToOrg || key <= query.After || (query.Category != "" && setting.Category != query.Category) {
			continue
		}
		if len(page.Items) == limit {
			page.NextAfter = page.Items[len(page.Items)-1].Setting.Key
			break
		}
		page.Items = append(page.Items, s.view(principal, setting, org, snapshot, platform))
	}
	return page, nil
}

func (s *Service) hasCategory(category string) bool {
	for _, setting := range s.reg.All() {
		if setting.Category == category {
			return true
		}
	}
	return false
}

// Categories returns the categories of the registry, sorted.
func (s *Service) Categories() []string {
	seen := map[string]bool{}
	for _, setting := range s.reg.All() {
		seen[setting.Category] = true
	}
	out := make([]string, 0, len(seen))
	for category := range seen {
		out = append(out, category)
	}
	sort.Strings(out)
	return out
}

// Get returns one setting (scope settings:read). A key that is not
// registered, or that the organization may not see, is ErrNotFound.
func (s *Service) Get(ctx context.Context, principal model.Principal, key string) (View, error) {
	if err := authorize(principal, model.ScopeSettingsRead); err != nil {
		return View{}, err
	}
	setting, err := s.visible(key)
	if err != nil {
		return View{}, err
	}
	return s.getView(ctx, principal, setting)
}

func (s *Service) getView(ctx context.Context, principal model.Principal, setting *Setting) (View, error) {
	org, err := s.d.Orgs.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return View{}, fmt.Errorf("settings: get organization: %w", err)
	}
	snapshot, platform, err := s.inputs(ctx, principal.OrgID)
	if err != nil {
		return View{}, err
	}
	return s.view(principal, setting, org, snapshot, platform), nil
}

// UpdateInput changes the organization's own value of one setting.
type UpdateInput struct {
	// Key is the catalog key.
	Key string
	// Value is the new value (a JSON-like value; see Setting.Parse); nil
	// returns the setting to the plan's or the default value.
	Value any
	// RequestID correlates the audit event with the adapter's logs.
	RequestID string
}

// Update sets, or with a nil value resets, the organization's own value
// (scope settings:write). Errors: ErrUnauthenticated, ErrPermissionDenied,
// ErrNotFound (unknown or invisible key), ErrInvalid (wrong type), a
// SETTING_NOT_EDITABLE rejection (the catalog does not let organizations
// change the key, or a staff override is in force; its details name the
// source) and a SETTING_OUT_OF_RANGE rejection (outside the range the plan
// allows; its details name the range).
func (s *Service) Update(ctx context.Context, principal model.Principal, in UpdateInput) (View, error) {
	if err := authorize(principal, model.ScopeSettingsWrite); err != nil {
		return View{}, err
	}
	setting, err := s.visible(in.Key)
	if err != nil {
		return View{}, err
	}
	current, err := s.getView(ctx, principal, setting)
	if err != nil {
		return View{}, err
	}
	switch {
	case !setting.OrgEditable():
		return View{}, notEditable(setting, current.Source, "organizations cannot change "+setting.Key)
	case current.Override != nil:
		return View{}, notEditable(setting, SourceOverride, "a staff override is in force for "+setting.Key+"; ask support to clear it")
	}
	if in.Value == nil {
		err = s.reset(ctx, principal, setting, in.RequestID)
	} else {
		err = s.set(ctx, principal, setting, current.OrgRange, in)
	}
	if err != nil {
		return View{}, err
	}
	s.cache.invalidateOrg(principal.OrgID)
	return s.getView(ctx, principal, setting)
}

func (s *Service) set(ctx context.Context, principal model.Principal, setting *Setting, allowed Range, in UpdateInput) error {
	value, err := parseValue(setting, in.Value)
	if err != nil {
		return err
	}
	if !setting.Contains(allowed, value) {
		return outOfRange(setting, allowed)
	}
	if setting.Guard != nil {
		if err := setting.Guard(ctx, value); err != nil {
			return err
		}
	}
	stored := model.OrgSetting{Key: setting.Key, Value: setting.Encode(value), UpdatedBy: principal.ActorID(), UpdatedAt: s.d.Clock.Now()}
	if err := stored.Validate(); err != nil {
		return fmt.Errorf("settings: %w", err)
	}
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Settings.PutOrganizationSetting(ctx, principal.OrgID, stored); err != nil {
			return err //nolint:wrapcheck // wrapped below.
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{
			Action: ActionUpdatePrefix + setting.Key, ResultReason: audit.ResultOK, RequestID: in.RequestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return fmt.Errorf("settings: update %s: %w", setting.Key, err)
	}
	return nil
}

func (s *Service) reset(ctx context.Context, principal model.Principal, setting *Setting, requestID string) error {
	err := s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		removed, err := tx.Settings.DeleteOrganizationSetting(ctx, principal.OrgID, setting.Key)
		if err != nil || !removed {
			return err //nolint:wrapcheck // wrapped below; resetting nothing changes nothing and is not audited.
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{
			Action: ActionResetPrefix + setting.Key, ResultReason: audit.ResultOK, RequestID: requestID,
		})
		return err //nolint:wrapcheck // wrapped below.
	})
	if err != nil {
		return fmt.Errorf("settings: reset %s: %w", setting.Key, err)
	}
	return nil
}
