package model

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalLocalPart(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"ana":                   "ana",
		"Ana.Bo":                "ana.bo",
		"reply+123":             "reply+123",
		"a_b-c":                 "a_b-c",
		strings.Repeat("x", 64): strings.Repeat("x", 64),
	} {
		got, err := CanonicalLocalPart(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", ".ana", "ana.", "a..b", "a b", "a@b", "*", "ünï", "a\"b", strings.Repeat("x", 65)} {
		_, err := CanonicalLocalPart(in)
		require.ErrorIs(t, err, ErrInvalid, "%q", in)
	}
}

func TestCanonicalRoutePattern(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"reply+*": "reply+*",
		"*":       "*",
		"*-Bot":   "*-bot",
		"support": "support",
	} {
		got, err := CanonicalRoutePattern(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "a*b*", "**", ".a*", "a*.", "a..*", "a b*", "a@*", strings.Repeat("x", 65)} {
		_, err := CanonicalRoutePattern(in)
		require.ErrorIs(t, err, ErrInvalid, "%q", in)
	}
}

func TestMatchRoutePattern(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		pattern, local string
		want           bool
	}{
		{"reply+*", "reply+123", true},
		{"reply+*", "reply+", true},
		{"reply+*", "reply", false},
		{"reply+*", "xreply+1", false},
		{"*", "anything", true},
		{"*-bot", "help-bot", true},
		{"*-bot", "help-bots", false},
		{"a*a", "a", false},
		{"a*a", "aa", true},
		{"support", "support", true},
		{"support", "support2", false},
	} {
		assert.Equal(t, tc.want, MatchRoutePattern(tc.pattern, tc.local), "%s ~ %s", tc.pattern, tc.local)
	}
}

func TestRouteSpecificity(t *testing.T) {
	t.Parallel()
	assert.Greater(t, RouteSpecificity("support"), RouteSpecificity(strings.Repeat("x", 63)+"*"))
	assert.Greater(t, RouteSpecificity("reply+*"), RouteSpecificity("*"))
	assert.Equal(t, 0, RouteSpecificity("*"))
}

func TestSplitAddress(t *testing.T) {
	t.Parallel()
	l, d, ok := SplitAddress("ana@example.com")
	require.True(t, ok)
	assert.Equal(t, "ana", l)
	assert.Equal(t, "example.com", d)
	for _, in := range []string{"", "ana", "@example.com", "ana@", "a@b@c"} {
		_, _, ok := SplitAddress(in)
		assert.False(t, ok, in)
	}
}

func TestValidShard(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"default", "eu-1", strings.Repeat("a", 32)} {
		assert.True(t, ValidShard(s), s)
	}
	for _, s := range []string{"", "EU", "eu_1", "eu 1", strings.Repeat("a", 33)} {
		assert.False(t, ValidShard(s), s)
	}
}

func TestMailboxStatus(t *testing.T) {
	t.Parallel()
	for _, s := range []MailboxStatus{MailboxProvisioning, MailboxActive, MailboxFailed} {
		assert.True(t, s.Valid())
	}
	assert.False(t, MailboxStatus("gone").Valid())
	for _, r := range []string{MailboxRejected, MailboxConflict, MailboxUnavailable} {
		assert.True(t, ValidMailboxStatusReason(r))
	}
	assert.False(t, ValidMailboxStatusReason("other"))
}

func TestCheckMailboxStatusReport(t *testing.T) {
	t.Parallel()
	now := time.Unix(1, 0)
	require.NoError(t, CheckMailboxStatusReport(MailboxStatusReport{Status: MailboxActive, ObservedUpdatedAt: now}))
	require.NoError(t, CheckMailboxStatusReport(MailboxStatusReport{Status: MailboxFailed, Reason: MailboxConflict, ObservedUpdatedAt: now}))
	for name, r := range map[string]MailboxStatusReport{
		"provisioning":  {Status: MailboxProvisioning, ObservedUpdatedAt: now},
		"active reason": {Status: MailboxActive, Reason: MailboxConflict, ObservedUpdatedAt: now},
		"bad reason":    {Status: MailboxFailed, Reason: "x", ObservedUpdatedAt: now},
		"no time":       {Status: MailboxActive},
	} {
		require.ErrorIs(t, CheckMailboxStatusReport(r), ErrInvalid, name)
	}
}

func inboxFixtures(t *testing.T) (OrgID, DomainID, time.Time) {
	t.Helper()
	return NewOrgID(UUID{1}), NewDomainID(UUID{2}), time.Unix(100, 0)
}

func TestCheckInboundSettings(t *testing.T) {
	t.Parallel()
	org, dom, now := inboxFixtures(t)
	ok := InboundSettings{OrgID: org, DomainID: dom, Enabled: true, Shard: DefaultShard, UpdatedAt: now}
	require.NoError(t, CheckInboundSettings(org, &ok))
	for name, mutate := range map[string]func(s *InboundSettings){
		"org":    func(s *InboundSettings) { s.OrgID = NewOrgID(UUID{9}) },
		"domain": func(s *InboundSettings) { s.DomainID = "" },
		"shard":  func(s *InboundSettings) { s.Shard = "Bad" },
		"time":   func(s *InboundSettings) { s.UpdatedAt = time.Time{} },
	} {
		s := ok
		mutate(&s)
		require.ErrorIs(t, CheckInboundSettings(org, &s), ErrInvalid, name)
	}
	require.ErrorIs(t, CheckInboundSettings("", &ok), ErrInvalid)
}

func TestCheckMailbox(t *testing.T) {
	t.Parallel()
	org, dom, now := inboxFixtures(t)
	ok := Mailbox{
		ID: NewMailboxID(UUID{3}), OrgID: org, DomainID: dom, LocalPart: "ana", QuotaBytes: DefaultMailboxQuota,
		OwnerUserID: NewUserID(UUID{4}), Active: true, Status: MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, CheckMailbox(org, &ok))
	failed := ok
	failed.Status, failed.StatusReason = MailboxFailed, MailboxRejected
	require.NoError(t, CheckMailbox(org, &failed))
	for name, mutate := range map[string]func(m *Mailbox){
		"id":         func(m *Mailbox) { m.ID = "" },
		"org":        func(m *Mailbox) { m.OrgID = NewOrgID(UUID{9}) },
		"local":      func(m *Mailbox) { m.LocalPart = "Ana" },
		"quota low":  func(m *Mailbox) { m.QuotaBytes = MinMailboxQuota - 1 },
		"quota high": func(m *Mailbox) { m.QuotaBytes = MaxMailboxQuota + 1 },
		"status":     func(m *Mailbox) { m.Status = "x" },
		"reason":     func(m *Mailbox) { m.StatusReason = MailboxRejected },
		"failed":     func(m *Mailbox) { m.Status = MailboxFailed },
		"bad reason": func(m *Mailbox) { m.Status, m.StatusReason = MailboxFailed, "x" },
		"time":       func(m *Mailbox) { m.UpdatedAt = time.Time{} },
		"owner":      func(m *Mailbox) { m.OwnerUserID = "usr_x" },
	} {
		m := ok
		mutate(&m)
		require.ErrorIs(t, CheckMailbox(org, &m), ErrInvalid, name)
	}
}

func TestCheckAlias(t *testing.T) {
	t.Parallel()
	org, dom, now := inboxFixtures(t)
	ok := Alias{ID: NewAliasID(UUID{3}), OrgID: org, DomainID: dom, LocalPart: "sales", Targets: []string{"ana@example.com"}, CreatedAt: now}
	require.NoError(t, CheckAlias(org, &ok))
	catch := ok
	catch.LocalPart = CatchAllLocalPart
	require.NoError(t, CheckAlias(org, &catch))
	assert.True(t, catch.CatchAll())
	assert.False(t, ok.CatchAll())
	for name, mutate := range map[string]func(a *Alias){
		"id":       func(a *Alias) { a.ID = "" },
		"local":    func(a *Alias) { a.LocalPart = "a b" },
		"none":     func(a *Alias) { a.Targets = nil },
		"many":     func(a *Alias) { a.Targets = make([]string, MaxAliasTargets+1) },
		"upper":    func(a *Alias) { a.Targets = []string{"ana@EXAMPLE.com"} },
		"dup":      func(a *Alias) { a.Targets = []string{"ana@example.com", "ana@example.com"} },
		"no at":    func(a *Alias) { a.Targets = []string{"ana"} },
		"no time":  func(a *Alias) { a.CreatedAt = time.Time{} },
		"tenant":   func(a *Alias) { a.OrgID = NewOrgID(UUID{9}) },
		"no dom":   func(a *Alias) { a.DomainID = "" },
		"star mix": func(a *Alias) { a.LocalPart = "a*" },
	} {
		a := ok
		mutate(&a)
		require.ErrorIs(t, CheckAlias(org, &a), ErrInvalid, name)
	}
}

func TestCheckInboundRoute(t *testing.T) {
	t.Parallel()
	org, dom, now := inboxFixtures(t)
	ok := InboundRoute{
		ID: NewInboundRouteID(UUID{3}), OrgID: org, DomainID: dom, Pattern: "reply+*",
		WebhookURL: "https://app.example.com/hook", SecretSealed: []byte{1}, CreatedAt: now,
	}
	require.NoError(t, CheckInboundRoute(org, &ok))
	for name, mutate := range map[string]func(r *InboundRoute){
		"id":      func(r *InboundRoute) { r.ID = "" },
		"pattern": func(r *InboundRoute) { r.Pattern = "Reply+*" },
		"http":    func(r *InboundRoute) { r.WebhookURL = "http://app.example.com/" },
		"no host": func(r *InboundRoute) { r.WebhookURL = "https:///x" },
		"long":    func(r *InboundRoute) { r.WebhookURL = "https://a.example/" + strings.Repeat("x", MaxRouteURLLen) },
		"bad url": func(r *InboundRoute) { r.WebhookURL = "https://a b\x00" },
		"secret":  func(r *InboundRoute) { r.SecretSealed = nil },
		"time":    func(r *InboundRoute) { r.CreatedAt = time.Time{} },
	} {
		r := ok
		mutate(&r)
		require.ErrorIs(t, CheckInboundRoute(org, &r), ErrInvalid, name)
	}
	assert.Equal(t, "inbound_route.secret|"+string(org)+"|"+string(ok.ID), string(InboundRouteSecretAAD(org, ok.ID)))
}

func TestInboxIDs(t *testing.T) {
	t.Parallel()
	uuid := UUID{0x01, 0x93}
	mailboxID := NewMailboxID(uuid)
	assert.True(t, strings.HasPrefix(string(mailboxID), "mbx_"))
	got, err := ParseMailboxID(string(mailboxID))
	require.NoError(t, err)
	back, err := got.UUID()
	require.NoError(t, err)
	assert.Equal(t, uuid, back)

	aliasID := NewAliasID(uuid)
	assert.True(t, strings.HasPrefix(string(aliasID), "als_"))
	_, err = ParseAliasID(string(aliasID))
	require.NoError(t, err)
	back, err = aliasID.UUID()
	require.NoError(t, err)
	assert.Equal(t, uuid, back)

	rt := NewInboundRouteID(uuid)
	assert.True(t, strings.HasPrefix(string(rt), "rte_"))
	_, err = ParseInboundRouteID(string(rt))
	require.NoError(t, err)
	back, err = rt.UUID()
	require.NoError(t, err)
	assert.Equal(t, uuid, back)

	_, err = ParseMailboxID(string(aliasID))
	require.ErrorIs(t, err, ErrInvalid)
	_, err = ParseAliasID("als_x")
	require.ErrorIs(t, err, ErrInvalid)
	_, err = ParseInboundRouteID(string(mailboxID))
	require.ErrorIs(t, err, ErrInvalid)
}

func FuzzCanonicalLocalPart(f *testing.F) {
	for _, s := range []string{"ana", "Ana.Bo", "a..b", ".x", "reply+1", "ü", strings.Repeat("A", 64), "a*"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, err := CanonicalLocalPart(in)
		if err != nil {
			return
		}
		again, err := CanonicalLocalPart(out)
		if err != nil || again != out {
			t.Fatalf("not idempotent: %q -> %q -> %q (%v)", in, out, again, err)
		}
		if out == "" || len(out) > MaxLocalPartLen || out != strings.ToLower(out) {
			t.Fatalf("bad output %q", out)
		}
		if !MatchRoutePattern(out, out) {
			t.Fatalf("an exact pattern must match itself: %q", out)
		}
	})
}

func FuzzCanonicalRoutePattern(f *testing.F) {
	for _, s := range []string{"reply+*", "*", "*-Bot", "a*b*", "support", "..*", strings.Repeat("x", 63) + "*"} {
		f.Add(s, "reply+42")
	}
	f.Fuzz(func(t *testing.T, in, local string) {
		out, err := CanonicalRoutePattern(in)
		if err != nil {
			return
		}
		again, err := CanonicalRoutePattern(out)
		if err != nil || again != out {
			t.Fatalf("not idempotent: %q -> %q -> %q (%v)", in, out, again, err)
		}
		literal := strings.Replace(out, "*", "", 1)
		if !MatchRoutePattern(out, literal) {
			t.Fatalf("%q does not match its own literal %q", out, literal)
		}
		if !strings.Contains(out, "*") && MatchRoutePattern(out, local) != (local == out) {
			t.Fatalf("exact pattern %q must match only itself, not %q", out, local)
		}
		if RouteSpecificity(out) < 0 {
			t.Fatalf("negative specificity for %q", out)
		}
	})
}
