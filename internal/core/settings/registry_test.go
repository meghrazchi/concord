package settings_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
)

// validInt is a complete setting; the table below breaks one field at a time.
func validInt() settings.Setting {
	return settings.Setting{
		Key: "sending.test_limit", Category: "sending", Description: "A limit.", Type: settings.TypeInt,
		Default: int64(10), Min: int64(1), Max: int64(100), Scope: settings.ScopeOrganization,
		PlanLimit:  func(l plan.Limits) int64 { return int64(l.DailySends) },
		StaffRoles: []settings.StaffRole{settings.StaffAdmin}, OrgRoles: []model.Role{model.RoleOwner},
	}
}

func TestDefaultRegistryIsValid(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	require.NotEmpty(t, registry.Keys())
	for _, setting := range registry.All() {
		require.NoError(t, setting.Validate(), setting.Key)
		assert.NotNil(t, setting.Default, "%s has a default", setting.Key)
		assert.NotEmpty(t, setting.StaffRoles, "%s names the staff roles that may change it", setting.Key)
		if setting.Type == settings.TypeInt || setting.Type == settings.TypeDuration {
			assert.NotNil(t, setting.Min, "%s has a range", setting.Key)
		}
	}
}

func TestEverySettingKeyIsRegisteredOnceAndSorted(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	keys := registry.Keys()
	assert.IsIncreasing(t, keys)
	for _, key := range keys {
		setting, ok := registry.Lookup(key)
		require.True(t, ok)
		assert.Equal(t, key, setting.Key)
	}
	_, ok := registry.Lookup("nope.nothing")
	assert.False(t, ok)
}

// The platform defaults of the limits equal the default plan, so a platform
// without staff values behaves like a free organization.
func TestLimitDefaultsMatchTheDefaultPlan(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	plans, err := plan.Default()
	require.NoError(t, err)
	defaultPlan, err := plans.Lookup(plans.DefaultName())
	require.NoError(t, err)
	for _, setting := range registry.All() {
		if setting.PlanLimit != nil {
			assert.Equal(t, setting.PlanLimit(defaultPlan.Limits), setting.Default, setting.Key)
		}
	}
}

// Every plan value of plans.yaml is inside the setting's range, so no plan
// can make a limit the catalog refuses.
func TestEveryPlanValueIsInsideTheSettingRange(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	plans, err := plan.Default()
	require.NoError(t, err)
	for _, name := range plans.Names() {
		found, err := plans.Lookup(name)
		require.NoError(t, err)
		for _, setting := range registry.All() {
			if setting.PlanLimit == nil {
				continue
			}
			value := setting.PlanLimit(found.Limits)
			assert.True(t, setting.Contains(setting.FullRange(), value), "plan %s: %s = %d", name, setting.Key, value)
		}
	}
}

func TestRegistryRejectsAnIncompleteSetting(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		mutate func(*settings.Setting)
		want   string
	}{
		"no default":            {func(s *settings.Setting) { s.Default = nil }, "default"},
		"default of wrong type": {func(s *settings.Setting) { s.Default = "ten" }, "default"},
		"default below Min":     {func(s *settings.Setting) { s.Default = int64(0) }, "inside [Min, Max]"},
		"default above Max":     {func(s *settings.Setting) { s.Default = int64(101) }, "inside [Min, Max]"},
		"no Min":                {func(s *settings.Setting) { s.Min = nil }, "Min and a Max"},
		"no Max":                {func(s *settings.Setting) { s.Max = nil }, "Min and a Max"},
		"Min above Max":         {func(s *settings.Setting) { s.Min, s.Max = int64(50), int64(5) }, "Min <= Max"},
		"range of wrong type":   {func(s *settings.Setting) { s.Max = "big" }, "Min <= Max"},
		"no staff roles":        {func(s *settings.Setting) { s.StaffRoles = nil }, "staff roles"},
		"unknown staff role":    {func(s *settings.Setting) { s.StaffRoles = []settings.StaffRole{"root"} }, "unknown staff role"},
		"no org roles":          {func(s *settings.Setting) { s.OrgRoles = nil }, "organization roles"},
		"org role without scope": {func(s *settings.Setting) {
			s.OrgRoles = []model.Role{model.RoleMailboxUser}
		}, "does not hold"},
		"no description": {func(s *settings.Setting) { s.Description = "" }, "description"},
		"unknown type":   {func(s *settings.Setting) { s.Type = "float" }, "unknown type"},
		"unknown scope":  {func(s *settings.Setting) { s.Scope = "domain" }, "unknown scope"},
		"bad key":        {func(s *settings.Setting) { s.Key = "Sending" }, "dotted"},
		"key too long": {func(s *settings.Setting) {
			s.Key = "sending." + string(make([]byte, 0)) + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}, "at most"},
		"category mismatch": {func(s *settings.Setting) { s.Category = "mail" }, "category"},
		"platform with plan limit": {func(s *settings.Setting) {
			s.Scope, s.OrgRoles = settings.ScopePlatform, nil
		}, "platform-scoped"},
		"plan scope without plan limit": {func(s *settings.Setting) {
			s.Scope, s.OrgRoles, s.PlanLimit = settings.ScopePlan, nil, nil
		}, "plan-scoped"},
		"plan scope with org role": {func(s *settings.Setting) { s.Scope = settings.ScopePlan }, "plan-scoped"},
		"plan limit on a bool": {func(s *settings.Setting) {
			s.Type, s.Default, s.Min, s.Max = settings.TypeBool, true, nil, nil
		}, "only an int"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			setting := validInt()
			tc.mutate(&setting)
			err := setting.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			_, registryErr := settings.NewRegistry(setting)
			require.Error(t, registryErr, "a registry refuses the incomplete setting")
		})
	}
}

func TestRegistryRejectsTypeSpecificGaps(t *testing.T) {
	t.Parallel()
	enum := settings.Setting{
		Key: "mail.tone", Category: "mail", Description: "A tone.", Type: settings.TypeEnum, Default: "plain", Allowed: []string{"plain", "rich"},
		Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
	}
	require.NoError(t, enum.Validate())
	oneValue := enum
	oneValue.Allowed = []string{"plain"}
	require.ErrorContains(t, oneValue.Validate(), "two allowed values")
	outside := enum
	outside.Default = "fancy"
	require.ErrorContains(t, outside.Validate(), "default is invalid")

	text := settings.Setting{
		Key: "mail.footer", Category: "mail", Description: "A footer.", Type: settings.TypeString, Default: "hi", MaxLen: 10,
		Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
	}
	require.NoError(t, text.Validate())
	noLen := text
	noLen.MaxLen = 0
	require.ErrorContains(t, noLen.Validate(), "MaxLen")
	longDefault := text
	longDefault.Default = "this default is too long"
	require.ErrorContains(t, longDefault.Validate(), "MaxLen")

	flag := settings.Setting{
		Key: "mail.flag", Category: "mail", Description: "A flag.", Type: settings.TypeBool, Default: false,
		Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
	}
	require.NoError(t, flag.Validate())

	span := settings.Setting{
		Key: "mail.timeout", Category: "mail", Description: "A timeout.", Type: settings.TypeDuration, Default: time.Minute,
		Min: time.Second, Max: time.Hour, Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
	}
	require.NoError(t, span.Validate())
	span.Default = 2 * time.Hour
	require.ErrorContains(t, span.Validate(), "inside [Min, Max]")
}

func TestRegistryRejectsDuplicatesAndJoinsErrors(t *testing.T) {
	t.Parallel()
	_, err := settings.NewRegistry(validInt(), validInt())
	require.ErrorContains(t, err, "registered twice")

	broken, alsoBroken := validInt(), validInt()
	broken.Default, alsoBroken.Key = nil, "sending.other"
	alsoBroken.StaffRoles = nil
	_, err = settings.NewRegistry(broken, alsoBroken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default")
	assert.Contains(t, err.Error(), "staff roles", "every invalid setting is reported")
}

func TestPermissionHelpers(t *testing.T) {
	t.Parallel()
	setting := validInt()
	assert.True(t, setting.OrgEditable())
	assert.True(t, setting.OrgRoleMayChange(model.RoleOwner))
	assert.False(t, setting.OrgRoleMayChange(model.RoleAdmin), "only the listed roles")
	assert.True(t, setting.StaffMayChange(settings.StaffAdmin))
	assert.False(t, setting.StaffMayChange(settings.StaffSupport))
	setting.Scope = settings.ScopePlan
	assert.False(t, setting.OrgEditable())
	assert.False(t, setting.OrgRoleMayChange(model.RoleOwner), "a plan-scoped setting has no organization editor")
}

func TestValueCodecForEveryType(t *testing.T) {
	t.Parallel()
	enum := settings.Setting{Type: settings.TypeEnum, Allowed: []string{"plain", "rich"}}
	text := settings.Setting{Type: settings.TypeString, MaxLen: 8}
	number := settings.Setting{Type: settings.TypeInt}
	flag := settings.Setting{Type: settings.TypeBool}
	span := settings.Setting{Type: settings.TypeDuration}
	tests := map[string]struct {
		setting settings.Setting
		raw     any
		want    any
		encoded string
		bad     bool
	}{
		"int":                  {number, int64(5), int64(5), "5", false},
		"int from go int":      {number, 5, int64(5), "5", false},
		"int from json number": {number, float64(120), int64(120), "120", false},
		"int fraction":         {number, 1.5, nil, "", true},
		"int huge float":       {number, float64(1 << 60), nil, "", true},
		"int from string":      {number, "5", nil, "", true},
		"bool":                 {flag, true, true, "true", false},
		"bool from string":     {flag, "true", nil, "", true},
		"duration string":      {span, "90s", 90 * time.Second, "1m30s", false},
		"duration typed":       {span, time.Hour, time.Hour, "1h0m0s", false},
		"duration junk":        {span, "soon", nil, "", true},
		"duration number":      {span, 90, nil, "", true},
		"enum":                 {enum, "rich", "rich", "rich", false},
		"enum outside":         {enum, "fancy", nil, "", true},
		"enum number":          {enum, 1, nil, "", true},
		"string":               {text, "hello", "hello", "hello", false},
		"string control char":  {text, "a\nb", nil, "", true},
		"string number":        {text, 7, nil, "", true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.setting.Parse(tc.raw)
			if tc.bad {
				require.ErrorIs(t, err, settings.ErrType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			encoded := tc.setting.Encode(got)
			assert.Equal(t, tc.encoded, encoded)
			decoded, err := tc.setting.Decode(encoded)
			require.NoError(t, err)
			assert.Equal(t, got, decoded, "decoding the stored text gives the value back")
		})
	}
	for name, setting := range map[string]settings.Setting{"int": number, "bool": flag, "duration": span, "enum": enum} {
		_, err := setting.Decode("not-a-value")
		require.ErrorIs(t, err, settings.ErrType, name)
	}
	_, err := (&settings.Setting{Type: "float"}).Decode("1")
	require.ErrorIs(t, err, settings.ErrType)
	_, err = (&settings.Setting{Type: "float"}).Parse(1)
	require.ErrorIs(t, err, settings.ErrType)
	assert.Equal(t, "1h0m0s", span.JSONValue(time.Hour))
	assert.Equal(t, int64(3), number.JSONValue(int64(3)))
}

func TestRangesPerType(t *testing.T) {
	t.Parallel()
	registry, err := settings.NewRegistry(
		validInt(),
		settings.Setting{
			Key: "mail.tone", Category: "mail", Description: "A tone.", Type: settings.TypeEnum, Default: "plain", Allowed: []string{"plain", "rich"},
			Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
		},
		settings.Setting{
			Key: "mail.footer", Category: "mail", Description: "A footer.", Type: settings.TypeString, Default: "hi", MaxLen: 4,
			Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
		},
		settings.Setting{
			Key: "mail.flag", Category: "mail", Description: "A flag.", Type: settings.TypeBool, Default: false,
			Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
		},
		settings.Setting{
			Key: "mail.timeout", Category: "mail", Description: "A timeout.", Type: settings.TypeDuration, Default: time.Minute,
			Min: time.Second, Max: time.Hour, Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
		},
	)
	require.NoError(t, err)
	get := func(key string) *settings.Setting { s, _ := registry.Lookup(key); return s }

	number := get("sending.test_limit")
	assert.True(t, number.Contains(number.FullRange(), int64(100)))
	assert.False(t, number.Contains(number.FullRange(), int64(101)))
	assert.Equal(t, int64(20), number.OrgRange(int64(20)).Max, "the plan caps an organization")
	assert.Equal(t, int64(100), number.OrgRange(int64(900)).Max, "never above the setting's own maximum")
	assert.Equal(t, int64(100), number.OrgRange(nil).Max)

	tone := get("mail.tone")
	assert.True(t, tone.Contains(tone.FullRange(), "rich"))
	assert.False(t, tone.Contains(tone.FullRange(), "fancy"))
	footer := get("mail.footer")
	assert.True(t, footer.Contains(footer.FullRange(), "abcd"))
	assert.False(t, footer.Contains(footer.FullRange(), "abcde"))
	assert.True(t, get("mail.flag").Contains(get("mail.flag").FullRange(), true))
	span := get("mail.timeout")
	assert.True(t, span.Contains(span.FullRange(), time.Minute))
	assert.False(t, span.Contains(span.FullRange(), 2*time.Hour))
	assert.False(t, (&settings.Setting{Type: "float"}).Contains(settings.Range{}, 1))
}
