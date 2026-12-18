package staff_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/staff"
	"github.com/meghrazchi/concord/internal/staff/stafftest"
)

var token32 = strings.Repeat("t", 32)

const (
	valid = `{"staff":[{"id":"stf-ada","subject":"Ada@Corp.test","role":"admin"}]}`
)

func TestRolePermissions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		role  staff.Role
		can   []staff.Permission
		cannt []staff.Permission
	}{
		{staff.RoleSupport, []staff.Permission{staff.PermRead}, []staff.Permission{staff.PermOrgSuspend, staff.PermCreditsWrite, staff.PermDisputesRead}},
		{staff.RoleSRE, []staff.Permission{staff.PermRead}, []staff.Permission{staff.PermSettingsWrite, staff.PermDisputesResolve}},
		{staff.RoleAbuse, []staff.Permission{staff.PermRead, staff.PermOrgSuspend, staff.PermDisputesResolve}, []staff.Permission{staff.PermOrgLifecycle, staff.PermOrgPlan, staff.PermCreditsWrite, staff.PermSettingsWrite}},
		{staff.RoleAdmin, staff.AllPermissions(), nil},
		{staff.Role("root"), nil, []staff.Permission{staff.PermRead}},
		{staff.Role(""), nil, []staff.Permission{staff.PermRead}},
	}
	for _, tt := range tests {
		t.Run(string(tt.role), func(t *testing.T) {
			t.Parallel()
			actor := staff.Actor{ID: "stf-x", Role: tt.role}
			for _, p := range tt.can {
				assert.True(t, actor.Can(p), p)
			}
			for _, p := range tt.cannt {
				assert.False(t, actor.Can(p), p)
			}
		})
	}
	assert.False(t, staff.Actor{Role: staff.RoleAdmin}.Can(staff.PermRead), "an actor without an ID holds nothing")
	assert.False(t, staff.Actor{ID: "x", Role: staff.RoleAdmin}.Can("admin:unknown"), "an unknown permission is denied")
	assert.Empty(t, staff.PermissionsOf("root"))
}

func TestParseRoster(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		json string
		ok   bool
	}{
		{"valid", valid, true},
		{"empty", `{"staff":[]}`, false},
		{"not json", `nope`, false},
		{"unknown field", `{"staff":[{"id":"stf-a","subject":"a","role":"admin","x":1}]}`, false},
		{"unknown role", `{"staff":[{"id":"stf-a","subject":"a","role":"root"}]}`, false},
		{"bad id", `{"staff":[{"id":"A B","subject":"a","role":"admin"}]}`, false},
		{"empty subject", `{"staff":[{"id":"stf-a","subject":" ","role":"admin"}]}`, false},
		{"duplicate id", `{"staff":[{"id":"stf-a","subject":"a","role":"admin"},{"id":"stf-a","subject":"b","role":"sre"}]}`, false},
		{"duplicate subject", `{"staff":[{"id":"stf-a","subject":"a","role":"admin"},{"id":"stf-b","subject":"A","role":"sre"}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			roster, err := staff.ParseRoster([]byte(tt.json))
			if !tt.ok {
				require.ErrorIs(t, err, staff.ErrRoster)
				return
			}
			require.NoError(t, err)
			member, found := roster.Lookup(" ADA@corp.test ")
			require.True(t, found, "subjects match case-insensitively")
			assert.Equal(t, "stf-ada", member.ID)
			byID, found := roster.ByID("stf-ada")
			require.True(t, found)
			assert.Equal(t, member, byID)
			_, found = roster.Lookup("bob@corp.test")
			assert.False(t, found)
			_, found = roster.ByID("stf-bob")
			assert.False(t, found)
		})
	}
	var none *staff.Roster
	_, found := none.Lookup("a")
	assert.False(t, found)
	_, found = none.ByID("a")
	assert.False(t, found)
}

func TestLoadRoster(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "roster.json")
	require.NoError(t, os.WriteFile(path, []byte(valid), 0o600))
	_, err := staff.LoadRoster(path)
	require.NoError(t, err)
	_, err = staff.LoadRoster(filepath.Join(t.TempDir(), "missing.json"))
	require.ErrorIs(t, err, staff.ErrRoster)
	_, err = staff.ParseRoster([]byte(strings.Repeat(" ", 2<<20)))
	require.ErrorIs(t, err, staff.ErrRoster)
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	roster, err := staff.ParseRoster([]byte(valid))
	require.NoError(t, err)
	identity, err := staff.NewIdentity(staff.IdentityConfig{IngressToken: token32, Roster: roster})
	require.NoError(t, err)
	header := func(subject, secret string) http.Header {
		h := http.Header{}
		if subject != "" {
			h.Set(staff.DefaultSubjectHeader, subject)
		}
		if secret != "" {
			h.Set(staff.DefaultIngressHeader, secret)
		}
		return h
	}
	tests := []struct {
		name    string
		header  http.Header
		wantErr error
	}{
		{"valid", header("ada@corp.test", token32), nil},
		{"no secret", header("ada@corp.test", ""), staff.ErrUnauthenticated},
		{"wrong secret", header("ada@corp.test", token32+"x"), staff.ErrUnauthenticated},
		{"no subject", header("", token32), staff.ErrUnauthenticated},
		{"not on roster", header("eve@corp.test", token32), staff.ErrNotStaff},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			member, err := identity.Authenticate(tt.header)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, staff.Actor{ID: "stf-ada", Role: staff.RoleAdmin}, member.Actor())
		})
	}

	for name, cfg := range map[string]staff.IdentityConfig{
		"short secret": {IngressToken: "short", Roster: roster},
		"no roster":    {IngressToken: token32},
		"same headers": {IngressToken: token32, Roster: roster, SubjectHeader: "X-A", IngressHeader: "x-a"},
	} {
		_, err := staff.NewIdentity(cfg)
		require.ErrorIs(t, err, staff.ErrIdentityConfig, name)
	}
}

func TestSessionCodec(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clock := now
	codec, err := staff.NewSessionCodec([]byte(token32), time.Hour, func() time.Time { return clock })
	require.NoError(t, err)
	assert.Equal(t, time.Hour, codec.TTL())

	value, issued, err := codec.Issue("stf-ada")
	require.NoError(t, err)
	got, err := codec.Verify(value)
	require.NoError(t, err)
	assert.Equal(t, issued, got)
	assert.True(t, got.CSRFMatches(issued.CSRFToken))
	assert.False(t, got.CSRFMatches(""))
	assert.False(t, got.CSRFMatches("other"))

	other, err := staff.NewSessionCodec([]byte(strings.Repeat("k", 32)), time.Hour, func() time.Time { return clock })
	require.NoError(t, err)
	for name, forged := range map[string]string{
		"other key": func() string { v, _, _ := other.Issue("stf-ada"); return v }(),
		"tampered":  strings.Replace(value, ".", "x.", 1),
		"no dot":    "abc",
		"empty":     "",
	} {
		_, err := codec.Verify(forged)
		require.ErrorIs(t, err, staff.ErrSession, name)
	}

	clock = now.Add(time.Hour)
	_, err = codec.Verify(value)
	require.ErrorIs(t, err, staff.ErrSession, "a session ends at its expiry")

	_, err = staff.NewSessionCodec([]byte("short"), 0, nil)
	require.Error(t, err)
	defaults, err := staff.NewSessionCodec([]byte(token32), 0, nil)
	require.NoError(t, err)
	assert.Equal(t, staff.DefaultSessionTTL, defaults.TTL())
}

func newAdmin(t *testing.T) (*staff.Admin, *stafftest.FakeAdmin) {
	t.Helper()
	core := &stafftest.FakeAdmin{}
	admin, err := staff.NewAdmin(core, token32, nil)
	require.NoError(t, err)
	return admin, core
}

func TestNewAdminRequiresClientAndToken(t *testing.T) {
	t.Parallel()
	_, err := staff.NewAdmin(nil, token32, nil)
	require.Error(t, err)
	_, err = staff.NewAdmin(&stafftest.FakeAdmin{}, "short", nil)
	require.Error(t, err)
}

func TestAdminOperations(t *testing.T) {
	t.Parallel()
	admin, core := newAdmin(t)
	ctx := staff.WithRequestID(context.Background(), "req_1")
	actor := staff.Actor{ID: "stf-ada", Role: staff.RoleAdmin}
	why := staff.Justification{Reason: "Goodwill (launch)", Ticket: "SUP-1"}
	soon := time.Now().Add(24 * time.Hour)

	_, err := admin.OrganizationSettings(ctx, actor, "org_a", "")
	require.NoError(t, err)
	_, err = admin.SetSettingOverride(ctx, actor, staff.SettingOverride{OrgID: "org_a", Key: "sending.daily_quota", Value: 5.0, Justification: why, ExpiresAt: soon})
	require.NoError(t, err)
	override := core.Last().Message.(*corev1.SetSettingOverrideRequest)
	assert.Equal(t, "stf-ada", override.GetStaffId())
	assert.Equal(t, "req_1", override.GetRequestId())
	assert.Equal(t, "req_1", core.Last().RequestID)
	assert.NotNil(t, override.GetExpireTime())
	_, err = admin.ClearSettingOverride(ctx, actor, "org_a", "sending.daily_quota", why)
	require.NoError(t, err)
	_, err = admin.SetPlatformSetting(ctx, actor, "sending.daily_quota", nil, why)
	require.NoError(t, err)
	_, err = admin.SuspendOrganization(ctx, actor, "org_a", "legal", why)
	require.NoError(t, err)
	_, err = admin.ResumeOrganization(ctx, actor, "org_a", why)
	require.NoError(t, err)
	_, err = admin.RestoreOrganization(ctx, actor, "org_a", why)
	require.NoError(t, err)
	_, err = admin.SetOrganizationPlan(ctx, actor, "org_a", "starter", why)
	require.NoError(t, err)
	page, err := admin.ListDomainDisputes(ctx, actor, "open", 1000, "")
	require.NoError(t, err)
	assert.Len(t, page.Disputes, 1)
	assert.EqualValues(t, staff.MaxPageSize, core.Last().Message.(*corev1.ListDomainDisputesRequest).GetPageSize(), "page size is clamped")
	_, err = admin.GetDomainDispute(ctx, actor, "dsp_1")
	require.NoError(t, err)
	_, err = admin.ResolveDomainDispute(ctx, actor, "dsp_1", "transfer", why)
	require.NoError(t, err)
	_, err = admin.CreditLedger(ctx, actor, "org_a", -3, "")
	require.NoError(t, err)
	assert.Zero(t, core.Last().Message.(*corev1.ListOrganizationCreditLedgerRequest).GetPageSize())
	_, created, err := admin.GrantCredit(ctx, actor, staff.CreditGrant{OrgID: "org_a", Amount: 5, Justification: why, IdempotencyKey: "grant-0001"})
	require.NoError(t, err)
	assert.True(t, created)
	_, _, err = admin.ReverseCredit(ctx, actor, "org_a", "cre_1", "reverse-0001", why)
	require.NoError(t, err)
	_, err = admin.SyncPaymentMethods(ctx, actor, true, staff.Justification{})
	require.NoError(t, err, "a dry run needs no justification")
	_, err = admin.SyncPaymentMethods(ctx, actor, false, why)
	require.NoError(t, err)
}

func TestAdminRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	admin, core := newAdmin(t)
	support := staff.Actor{ID: "stf-sue", Role: staff.RoleSupport}
	root := staff.Actor{ID: "stf-adm", Role: staff.RoleAdmin}
	why := staff.Justification{Reason: "ok", Ticket: "T-1"}
	far := time.Now().Add(2 * 366 * 24 * time.Hour)

	_, err := admin.SuspendOrganization(ctx, support, "org_a", "abuse", why)
	var denied *staff.DeniedError
	require.ErrorAs(t, err, &denied)
	require.ErrorIs(t, err, staff.ErrDenied)
	assert.Equal(t, staff.PermOrgSuspend, denied.Permission)
	assert.Contains(t, err.Error(), "admin:org.suspend")

	_, err = admin.OrganizationSettings(ctx, staff.Actor{ID: "x", Role: "root"}, "org_a", "")
	require.ErrorIs(t, err, staff.ErrDenied, "an unknown role fails closed")

	invalids := map[string]error{
		"bad org": func() error { _, e := admin.OrganizationSettings(ctx, root, "a", ""); return e }(),
		"bad key": func() error { _, e := admin.OrganizationSettings(ctx, root, "org_a", "Nope"); return e }(),
		"bad value": func() error {
			_, e := admin.SetSettingOverride(ctx, root, staff.SettingOverride{OrgID: "org_a", Key: "a.b", Value: []any{1}, Justification: why})
			return e
		}(),
		"far expiry": func() error {
			_, e := admin.SetSettingOverride(ctx, root, staff.SettingOverride{OrgID: "org_a", Key: "a.b", Value: 1.0, Justification: why, ExpiresAt: far})
			return e
		}(),
		"platform reason": func() error {
			_, e := admin.SetPlatformSetting(ctx, root, "a.b", 1.0, staff.Justification{Ticket: "T-1"})
			return e
		}(),
		"bad plan":       func() error { _, e := admin.SetOrganizationPlan(ctx, root, "org_a", "A B", why); return e }(),
		"bad dispute id": func() error { _, e := admin.GetDomainDispute(ctx, root, "x"); return e }(),
		"bad entry id":   func() error { _, _, e := admin.ReverseCredit(ctx, root, "org_a", "x", "reverse-0001", why); return e }(),
		"sync no reason": func() error { _, e := admin.SyncPaymentMethods(ctx, root, false, staff.Justification{}); return e }(),
		"resolve bad":    func() error { _, e := admin.ResolveDomainDispute(ctx, root, "dsp_1", "x", why); return e }(),
	}
	for name, err := range invalids {
		var invalid *staff.InvalidError
		require.ErrorAs(t, err, &invalid, name)
		assert.NotEmpty(t, invalid.Field, name)
	}
	assert.Empty(t, core.Calls(), "no refusal reaches the core")
}

func TestAdminCoreFailureIsReturned(t *testing.T) {
	t.Parallel()
	admin, core := newAdmin(t)
	core.Err = assert.AnError
	root := staff.Actor{ID: "stf-adm", Role: staff.RoleAdmin}
	why := staff.Justification{Reason: "ok", Ticket: "T-1"}
	ctx := context.Background()
	_, err := admin.SuspendOrganization(ctx, root, "org_a", "abuse", why)
	require.ErrorIs(t, err, assert.AnError)
	_, err = admin.ListDomainDisputes(ctx, root, "", 0, "")
	require.ErrorIs(t, err, assert.AnError)
	_, _, err = admin.GrantCredit(ctx, root, staff.CreditGrant{OrgID: "org_a", Amount: 1, Justification: why, IdempotencyKey: "grant-0001"})
	require.ErrorIs(t, err, assert.AnError)
}
