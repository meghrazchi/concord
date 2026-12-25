package settings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
)

// MaxKeyLen bounds a registered key. It is shorter than the stored key
// (model.MaxSettingKeyLen) because the key is part of the audit action name
// ("setting.override_clear.<key>", at most 64 characters).
const MaxKeyLen = 40

// Type is the type of a setting's value.
type Type string

// Setting types. In JSON an int is a whole number, a duration a string such
// as "90s" or "2h", a bool a boolean, an enum and a string a string, and an
// enum list an array of strings.
const (
	TypeInt      Type = "int"
	TypeBool     Type = "bool"
	TypeDuration Type = "duration"
	TypeEnum     Type = "enum"
	TypeString   Type = "string"
	// TypeEnumList is a non-empty list of distinct values of Allowed, kept
	// in the order of Allowed so two lists with the same members are equal.
	TypeEnumList Type = "enum_list"
)

// Valid reports whether t is a known type.
func (t Type) Valid() bool {
	switch t {
	case TypeInt, TypeBool, TypeDuration, TypeEnum, TypeString, TypeEnumList:
		return true
	}
	return false
}

// Scope is the widest layer at which a setting is changed.
type Scope string

// Scopes.
const (
	// ScopePlatform: only staff change it, for every organization.
	ScopePlatform Scope = "platform"
	// ScopePlan: the plan sets it and staff may override it for one
	// organization; the organization cannot change it.
	ScopePlan Scope = "plan"
	// ScopeOrganization: the organization may choose its own value inside
	// the range the plan allows.
	ScopeOrganization Scope = "organization"
)

// Valid reports whether s is a known scope.
func (s Scope) Valid() bool {
	return s == ScopePlatform || s == ScopePlan || s == ScopeOrganization
}

// Source is the layer an effective value came from.
type Source string

// Sources, in resolution order.
const (
	SourceDefault      Source = "default"
	SourcePlan         Source = "plan"
	SourceOrganization Source = "organization"
	SourceOverride     Source = "override"
)

// StaffRole is a platform staff role (ADR-026).
type StaffRole string

// Staff roles.
const (
	StaffAdmin   StaffRole = "admin"
	StaffSRE     StaffRole = "sre"
	StaffAbuse   StaffRole = "abuse"
	StaffSupport StaffRole = "support"
)

// Valid reports whether r is a known staff role.
func (r StaffRole) Valid() bool {
	return slices.Contains([]StaffRole{StaffAdmin, StaffSRE, StaffAbuse, StaffSupport}, r)
}

// Setting is one entry of the registry. Defaults and ranges are typed Go
// values: int64 for TypeInt, time.Duration for TypeDuration, bool, and
// string for TypeEnum and TypeString.
type Setting struct {
	// Key is the dotted key, for example "sending.daily_quota".
	Key string
	// Category groups settings in listings; it is the key's first segment.
	Category string
	// Description says what the setting does, in a sentence.
	Description string
	// Type is the value type.
	Type Type
	// Default is the platform default.
	Default any
	// Min and Max bound a numeric value (inclusive). A staff override or a
	// platform value may use the whole range; an organization is further
	// limited to the plan's value (see PlanLimit).
	Min, Max any
	// Allowed lists the values of an enum.
	Allowed []string
	// MaxLen bounds a string value, in bytes.
	MaxLen int
	// Normalize, for a string setting, validates a value and returns its
	// canonical form.
	Normalize func(string) (string, error)
	// Guard refuses an organization's own change that would hurt the caller,
	// for example an IP allowlist that leaves them out; staff overrides and
	// platform values are not guarded.
	Guard func(ctx context.Context, value any) error
	// Scope is the widest layer that changes the setting.
	Scope Scope
	// PlanLimit reads the plan's value of the setting from plans.yaml; nil
	// means the plan holds none. For an organization-scoped setting the plan
	// value is also the upper bound of the organization's own choice.
	PlanLimit func(plan.Limits) int64
	// PlanList reads the plan's list of an enum list setting from
	// plans.yaml; nil means the plan holds none, and a plan whose list is
	// empty leaves the platform value in force.
	PlanList func(plan.Plan) []string
	// Unplanned gives the value for an organization that has no plan, or one
	// the plan catalog no longer knows (ADR-027 addendum: it keeps its own
	// DailySendQuota); nil means the platform default applies.
	Unplanned func(model.Organization) (int64, bool)
	// StaffRoles are the staff roles that may override the setting for an
	// organization or set its platform value.
	StaffRoles []StaffRole
	// OrgRoles are the organization roles that may change it. API keys and
	// agent tokens carry scopes and no role, so they need the scope
	// settings:write; a console session also needs one of these roles.
	OrgRoles []model.Role
	// VisibleToOrg shows the setting to the organization.
	VisibleToOrg bool
	// Sensitive marks a setting that loosens a limit or touches security:
	// the agent tool settings.update needs the user's confirmation.
	Sensitive bool
}

// Range is what a value of a setting may be.
type Range struct {
	// Min and Max bound a numeric value; nil for other types.
	Min, Max any
	// Allowed lists the values of an enum; nil for other types.
	Allowed []string
	// MaxLen bounds a string value; zero for other types.
	MaxLen int
}

// Validate checks that the setting is complete and consistent: a default, a
// range and the permissions, so that a setting missing one fails the build.
func (s *Setting) Validate() error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("settings: %q: %s", s.Key, fmt.Sprintf(format, args...))
	}
	switch {
	case !model.ValidSettingKey(s.Key) || len(s.Key) > MaxKeyLen:
		return fail("the key must be dotted lower-case segments of at most %d characters", MaxKeyLen)
	case s.Category == "" || s.Category != s.Key[:len(s.Category)] || s.Key[len(s.Category)] != '.':
		return fail("the category must be the first segment of the key")
	case s.Description == "":
		return fail("a description is required")
	case !s.Type.Valid():
		return fail("unknown type %q", s.Type)
	case !s.Scope.Valid():
		return fail("unknown scope %q", s.Scope)
	}
	if err := s.validateRange(fail); err != nil {
		return err
	}
	return s.validatePermissions(fail)
}

func (s *Setting) validateRange(fail func(string, ...any) error) error {
	if s.Default == nil {
		return fail("a default is required")
	}
	value, err := s.Parse(s.Default)
	if err != nil {
		return fail("the default is invalid: %v", err)
	}
	if err := s.validateBounds(value, fail); err != nil {
		return err
	}
	if s.PlanLimit != nil && s.Type != TypeInt {
		return fail("only an int setting can take its value from the plan")
	}
	if s.PlanList != nil && s.Type != TypeEnumList {
		return fail("only an enum list setting can take its list from the plan")
	}
	return nil
}

// validateBounds checks the type-specific bounds against the parsed default.
func (s *Setting) validateBounds(value any, fail func(string, ...any) error) error {
	switch s.Type {
	case TypeInt, TypeDuration:
		if s.Min == nil || s.Max == nil {
			return fail("a numeric setting needs a Min and a Max")
		}
		low, okLow := ordinal(s.Min)
		high, okHigh := ordinal(s.Max)
		if !okLow || !okHigh || low > high {
			return fail("Min and Max must be of the setting's type with Min <= Max")
		}
		if !s.within(value, s.Min, s.Max) {
			return fail("the default must be inside [Min, Max]")
		}
	case TypeEnum, TypeEnumList:
		if len(s.Allowed) < 2 {
			return fail("an enum needs at least two allowed values")
		}
	case TypeString:
		if s.MaxLen <= 0 || s.MaxLen > model.MaxSettingValueLen || len(asString(value)) > s.MaxLen {
			return fail("a string needs MaxLen between 1 and %d, and its default must fit", model.MaxSettingValueLen)
		}
	case TypeBool:
	}
	return nil
}

// asString returns v when it is a string, and "" otherwise (Parse yields strings for string and enum settings).
func asString(v any) string {
	if text, isString := v.(string); isString {
		return text
	}
	return ""
}

// asInt64 returns v when it is an int64, and 0 otherwise (Parse yields int64 for int settings).
func asInt64(v any) int64 {
	if number, isInt := v.(int64); isInt {
		return number
	}
	return 0
}

func (s *Setting) validatePermissions(fail func(string, ...any) error) error {
	if len(s.StaffRoles) == 0 {
		return fail("the staff roles that may change it are required")
	}
	for _, role := range s.StaffRoles {
		if !role.Valid() {
			return fail("unknown staff role %q", role)
		}
	}
	for _, role := range s.OrgRoles {
		if !role.Can(model.ScopeSettingsWrite) {
			return fail("organization role %q does not hold %s", role, model.ScopeSettingsWrite)
		}
	}
	return s.validateScopeShape(fail)
}

// validateScopeShape checks that the roles and plan value fit the scope.
func (s *Setting) validateScopeShape(fail func(string, ...any) error) error {
	switch s.Scope {
	case ScopeOrganization:
		if len(s.OrgRoles) == 0 {
			return fail("an organization-scoped setting needs the organization roles that may change it")
		}
	case ScopePlan:
		if (s.PlanLimit == nil && s.PlanList == nil) || len(s.OrgRoles) > 0 {
			return fail("a plan-scoped setting reads the plan and no organization role changes it")
		}
	case ScopePlatform:
		if s.PlanLimit != nil || s.PlanList != nil || len(s.OrgRoles) > 0 {
			return fail("a platform-scoped setting has no plan value and no organization role")
		}
	}
	return nil
}

// OrgEditable reports whether an organization may set its own value.
func (s *Setting) OrgEditable() bool { return s.Scope == ScopeOrganization }

// OrgRoleMayChange reports whether a console member with role may change
// the setting (the member also needs the scope settings:write).
func (s *Setting) OrgRoleMayChange(role model.Role) bool {
	return s.OrgEditable() && slices.Contains(s.OrgRoles, role)
}

// StaffMayChange reports whether staff with role may override the setting
// or set its platform value.
func (s *Setting) StaffMayChange(role StaffRole) bool { return slices.Contains(s.StaffRoles, role) }

// FullRange is the range of a staff override and of a platform value.
func (s *Setting) FullRange() Range {
	return Range{Min: s.Min, Max: s.Max, Allowed: slices.Clone(s.Allowed), MaxLen: s.MaxLen}
}

// OrgRange is the range an organization may choose from: the whole range,
// except that the plan's value caps a setting that has one.
func (s *Setting) OrgRange(planValue any) Range {
	r := s.FullRange()
	if planValue != nil && s.Type == TypeInt {
		r.Max = min(asInt64(planValue), asInt64(r.Max))
	}
	return r
}

// Contains reports whether value (already parsed) is inside r.
func (s *Setting) Contains(r Range, value any) bool {
	switch s.Type {
	case TypeInt, TypeDuration:
		return s.within(value, r.Min, r.Max)
	case TypeEnum:
		return slices.Contains(r.Allowed, asString(value))
	case TypeEnumList:
		list, isList := value.([]string)
		return isList && len(list) > 0 && !slices.ContainsFunc(list, func(item string) bool { return !slices.Contains(r.Allowed, item) })
	case TypeString:
		return len(asString(value)) <= r.MaxLen
	case TypeBool:
		return true
	}
	return false
}

func (s *Setting) within(value, low, high any) bool {
	v, okValue := ordinal(value)
	l, okLow := ordinal(low)
	h, okHigh := ordinal(high)
	return okValue && okLow && okHigh && v >= l && v <= h
}

func ordinal(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case time.Duration:
		return int64(n), true
	}
	return 0, false
}

// ErrType is returned by Parse for a value of the wrong type.
var ErrType = errors.New("value has the wrong type")

// Parse converts a value from JSON (or a Go caller) to the setting's typed
// form. It checks the type and, for strings and enums, the shape; ranges are
// checked by the callers, which know which range applies. Errors wrap
// ErrType.
func (s *Setting) Parse(raw any) (any, error) {
	switch s.Type {
	case TypeInt:
		return parseInt(raw)
	case TypeBool:
		if b, ok := raw.(bool); ok {
			return b, nil
		}
	case TypeDuration:
		return parseDuration(raw)
	case TypeEnum:
		if text, ok := raw.(string); ok && slices.Contains(s.Allowed, text) {
			return text, nil
		}
		return nil, fmt.Errorf("%w: must be one of %v", ErrType, s.Allowed)
	case TypeString:
		if text, ok := raw.(string); ok && utf8.ValidString(text) && !slices.ContainsFunc([]rune(text), unicode.IsControl) {
			if s.Normalize == nil {
				return text, nil
			}
			canonical, err := s.Normalize(text)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrType, err)
			}
			return canonical, nil
		}
		return nil, fmt.Errorf("%w: must be text without control characters", ErrType)
	case TypeEnumList:
		return s.parseEnumList(raw)
	}
	return nil, fmt.Errorf("%w: expected %s", ErrType, s.Type)
}

// parseEnumList accepts a list of strings (a Go []string or the []any of
// decoded JSON). Every item must be an allowed value, none may repeat, and
// the list is not empty. The result is in the order of Allowed.
func (s *Setting) parseEnumList(raw any) (any, error) {
	var items []string
	switch list := raw.(type) {
	case []string:
		items = list
	case []any:
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%w: every item must be text", ErrType)
			}
			items = append(items, text)
		}
	default:
		return nil, fmt.Errorf("%w: must be a list of %v", ErrType, s.Allowed)
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: the list must not be empty", ErrType)
	}
	canonical := make([]string, 0, len(items))
	for _, allowed := range s.Allowed {
		switch count := countOf(items, allowed); {
		case count > 1:
			return nil, fmt.Errorf("%w: %q appears more than once", ErrType, allowed)
		case count == 1:
			canonical = append(canonical, allowed)
		}
	}
	if len(canonical) != len(items) {
		return nil, fmt.Errorf("%w: every item must be one of %v", ErrType, s.Allowed)
	}
	return canonical, nil
}

func countOf(items []string, wanted string) int {
	count := 0
	for _, item := range items {
		if item == wanted {
			count++
		}
	}
	return count
}

func parseInt(raw any) (any, error) {
	switch n := raw.(type) {
	case int64:
		return n, nil
	case int:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case float64:
		const exactLimit = 1 << 53 // JSON numbers are floats; beyond this they are not exact integers.
		if n == math.Trunc(n) && math.Abs(n) <= exactLimit {
			return int64(n), nil
		}
	}
	return nil, fmt.Errorf("%w: expected a whole number", ErrType)
}

func parseDuration(raw any) (any, error) {
	switch d := raw.(type) {
	case time.Duration:
		return d, nil
	case string:
		if parsed, err := time.ParseDuration(d); err == nil {
			return parsed, nil
		}
	}
	return nil, fmt.Errorf("%w: expected a duration such as \"90s\" or \"2h\"", ErrType)
}

// Encode returns the canonical text of a parsed value, the form the stores
// keep.
func (s *Setting) Encode(value any) string {
	switch v := value.(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	case time.Duration:
		return v.String()
	case string:
		return v
	case []string:
		return strings.Join(v, ",")
	}
	return fmt.Sprint(value)
}

// Decode parses the canonical text of a stored value.
func (s *Setting) Decode(text string) (any, error) {
	switch s.Type {
	case TypeInt:
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %q is not a whole number", ErrType, text)
		}
		return n, nil
	case TypeBool:
		b, err := strconv.ParseBool(text)
		if err != nil {
			return nil, fmt.Errorf("%w: %q is not a boolean", ErrType, text)
		}
		return b, nil
	case TypeDuration:
		return parseDuration(text)
	case TypeEnum, TypeString:
		return s.Parse(text)
	case TypeEnumList:
		return s.parseEnumList(strings.Split(text, ","))
	}
	return nil, fmt.Errorf("%w: unknown type", ErrType)
}

// JSONValue returns value in its JSON form: whole numbers as int64, a
// duration as its text.
func (s *Setting) JSONValue(value any) any {
	switch v := value.(type) {
	case time.Duration:
		return v.String()
	case []string:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = item
		}
		return items
	}
	return value
}
