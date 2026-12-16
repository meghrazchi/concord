package settings_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/plan"
	"github.com/meghrazchi/concord/internal/core/settings"
)

func TestEnumListCodec(t *testing.T) {
	t.Parallel()
	list := settings.Setting{Type: settings.TypeEnumList, Allowed: []string{"card", "sepa_debit", "paypal"}}
	tests := map[string]struct {
		raw     any
		want    []string
		encoded string
		bad     bool
	}{
		"one value":                    {[]string{"card"}, []string{"card"}, "card", false},
		"values of decoded JSON":       {[]any{"paypal", "card"}, []string{"card", "paypal"}, "card,paypal", false},
		"kept in the order of Allowed": {[]string{"paypal", "sepa_debit", "card"}, []string{"card", "sepa_debit", "paypal"}, "card,sepa_debit,paypal", false},
		"every allowed value":          {[]string{"card", "sepa_debit", "paypal"}, []string{"card", "sepa_debit", "paypal"}, "card,sepa_debit,paypal", false},
		"empty list":                   {[]string{}, nil, "", true},
		"nil list":                     {[]string(nil), nil, "", true},
		"a value that is not allowed":  {[]string{"card", "check"}, nil, "", true},
		"a repeated value":             {[]string{"card", "card"}, nil, "", true},
		"a number in the list":         {[]any{"card", 7}, nil, "", true},
		"one string, not a list":       {"card", nil, "", true},
		"a number":                     {3, nil, "", true},
		"null":                         {nil, nil, "", true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := list.Parse(tc.raw)
			if tc.bad {
				require.ErrorIs(t, err, settings.ErrType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.encoded, list.Encode(got))
			decoded, err := list.Decode(tc.encoded)
			require.NoError(t, err)
			assert.Equal(t, tc.want, decoded)
			assert.Equal(t, toAny(tc.want), list.JSONValue(got), "a JSON array of strings")
		})
	}

	t.Run("a stored value that no longer parses is refused by Decode", func(t *testing.T) {
		t.Parallel()
		_, err := list.Decode("card,check")
		require.ErrorIs(t, err, settings.ErrType)
		_, err = list.Decode("")
		require.ErrorIs(t, err, settings.ErrType)
	})

	t.Run("Contains checks every item against the range", func(t *testing.T) {
		t.Parallel()
		valueRange := settings.Range{Allowed: []string{"card", "paypal"}}
		assert.True(t, list.Contains(valueRange, []string{"card", "paypal"}))
		assert.False(t, list.Contains(valueRange, []string{"card", "sepa_debit"}))
		assert.False(t, list.Contains(valueRange, []string{}))
		assert.False(t, list.Contains(valueRange, "card"))
	})
}

func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func TestEnumListRegistration(t *testing.T) {
	t.Parallel()
	base := settings.Setting{
		Key: "billing.methods", Category: "billing", Description: "Methods.", Type: settings.TypeEnumList,
		Allowed: []string{"a", "b"}, Default: []string{"a"}, Scope: settings.ScopePlatform, StaffRoles: []settings.StaffRole{settings.StaffAdmin},
	}
	valid := base
	_, err := settings.NewRegistry(valid)
	require.NoError(t, err)

	tests := map[string]func(*settings.Setting){
		"fewer than two allowed values": func(s *settings.Setting) { s.Allowed = []string{"a"} },
		"a default outside the values":  func(s *settings.Setting) { s.Default = []string{"z"} },
		"an empty default":              func(s *settings.Setting) { s.Default = []string{} },
		"a plan list on a platform setting": func(s *settings.Setting) {
			s.PlanList = func(plan.Plan) []string { return nil }
		},
		"a plan list on an int setting": func(s *settings.Setting) {
			s.Type, s.Default, s.Min, s.Max = settings.TypeInt, int64(1), int64(0), int64(2)
			s.PlanList = func(plan.Plan) []string { return nil }
			s.Scope = settings.ScopePlan
		},
		"a plan-scoped setting that reads nothing from the plan": func(s *settings.Setting) { s.Scope = settings.ScopePlan },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			broken := base
			mutate(&broken)
			_, err := settings.NewRegistry(broken)
			require.Error(t, err)
		})
	}
}

func TestPaymentMethodsSetting(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	setting, ok := registry.Lookup(settings.KeyPaymentMethods)
	require.True(t, ok)

	assert.Equal(t, settings.TypeEnumList, setting.Type)
	assert.Equal(t, settings.ScopePlan, setting.Scope, "a plan narrows or widens it and staff override it")
	assert.Equal(t, []string{"card"}, setting.Default, "the platform default is card")
	assert.Equal(t, []string{"card", "sepa_debit", "us_bank_account", "bank_transfer", "paypal", "invoice"}, setting.Allowed)
	assert.True(t, setting.VisibleToOrg)
	assert.False(t, setting.OrgEditable(), "organizations read it and never change it")
	assert.True(t, setting.StaffMayChange(settings.StaffAdmin))
	assert.False(t, setting.StaffMayChange(settings.StaffSupport))
}

func TestPaymentMethodsResolveFromThePlanAndAnOverride(t *testing.T) {
	t.Parallel()
	catalog, err := plan.Parse([]byte(`
version: 1
default_plan: plain
restricted_plan: plain
plans:
  plain: {daily_sends: 10, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 1, max_body_retention_days: 30}
  wide: {daily_sends: 10, mailboxes: 1, storage_bytes: 1, mcp_hourly_budget: 1, max_body_retention_days: 30, payment_methods: [card, sepa_debit, invoice]}
`))
	require.NoError(t, err)
	fix := newFixture(t, func(deps *settings.Deps) { deps.Plans = catalog })
	ctx := t.Context()
	plain, wide := fix.org, fix.newOrg(t, "wide", "wide")

	read := func(org model.Organization) settings.Effective {
		t.Helper()
		got, err := fix.svc.Effective(ctx, org, settings.KeyPaymentMethods)
		require.NoError(t, err)
		return got
	}

	assert.Equal(t, []string{"card"}, read(plain).Value, "a plan with no list leaves the platform default")
	assert.Equal(t, settings.SourceDefault, read(plain).Source)
	assert.Equal(t, []string{"card", "sepa_debit", "invoice"}, read(wide).Value)
	assert.Equal(t, settings.SourcePlan, read(wide).Source)

	_, err = fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: wide.ID, Key: settings.KeyPaymentMethods, Value: []any{"invoice", "card"}, Reason: "net terms agreed", Ticket: "SUP-9",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"card", "invoice"}, read(wide).Value)
	assert.Equal(t, settings.SourceOverride, read(wide).Source)
	assert.Equal(t, []string{"card"}, read(plain).Value, "an override of one organization changes no other")

	_, err = fix.svc.SetOverride(ctx, fix.admin, settings.OverrideInput{
		OrgID: wide.ID, Key: settings.KeyPaymentMethods, Value: []any{"check"}, Reason: "x", Ticket: "SUP-9",
	})
	require.Error(t, err, "a method outside the catalog is refused")
}

func TestOrganizationsReadButNeverChangePaymentSettings(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	ctx := t.Context()
	owner := fix.owner(fix.org)

	view, err := fix.svc.Get(ctx, owner, settings.KeyPaymentMethods)
	require.NoError(t, err)
	assert.False(t, view.Editable)
	assert.Equal(t, []string{"card"}, view.Value)

	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyPaymentMethods, Value: []string{"invoice"}})
	require.Error(t, err)
	_, err = fix.svc.Update(ctx, owner, settings.UpdateInput{Key: settings.KeyPaymentGraceDays, Value: int64(90)})
	require.Error(t, err)

	grace, err := fix.svc.Get(ctx, owner, settings.KeyPaymentGraceDays)
	require.NoError(t, err)
	assert.False(t, grace.Editable)
	days, err := grace.Int(settings.MinPaymentGraceDays, settings.MaxPaymentGraceDays)
	require.NoError(t, err)
	assert.Equal(t, settings.DefaultPaymentGraceDays, days)
}

func TestPaymentGraceDaysIsAPlatformSettingWithinBounds(t *testing.T) {
	t.Parallel()
	registry, err := settings.Default()
	require.NoError(t, err)
	setting, ok := registry.Lookup(settings.KeyPaymentGraceDays)
	require.True(t, ok)
	assert.Equal(t, settings.ScopePlatform, setting.Scope)
	assert.Equal(t, int64(7), setting.Default)
	assert.Equal(t, int64(0), setting.Min)
	assert.Equal(t, int64(90), setting.Max)
	assert.True(t, setting.VisibleToOrg)
	assert.True(t, setting.StaffMayChange(settings.StaffAdmin))
}

func TestEffective_StringList(t *testing.T) {
	t.Parallel()
	list := []string{"card", "sepa_debit"}

	got, err := settings.Effective{Value: list}.StringList()

	require.NoError(t, err)
	assert.Equal(t, list, got)
	got[0] = "changed"
	assert.Equal(t, "card", list[0], "the caller owns a copy")

	_, err = settings.Effective{Value: int64(7)}.StringList()
	require.ErrorIs(t, err, settings.ErrType)
}
