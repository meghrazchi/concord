package bounce_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/bounce"
)

func TestClassify(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		code     int
		enhanced string
		text     string
		class    bounce.Class
		perm     bool
		scope    bounce.Scope
		status   string
	}{
		{"user unknown", 550, "5.1.1", "user unknown", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.1"},
		{"status in text", 550, "", "5.1.1 <x@example.com>: Recipient address rejected", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.1"},
		{"status after code in text", 550, "", "550 5.1.10 RESOLVER.ADR.RecipientNotFound", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.10"},
		{"bad domain", 550, "5.1.2", "host not found", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.2"},
		{"null mx", 556, "5.1.10", "null MX", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.10"},
		{"temporary bad mailbox", 450, "4.1.1", "try later", bounce.ClassSoft, false, bounce.ScopeNone, "4.1.1"},
		{"bad sender syntax", 553, "5.1.7", "sender", bounce.ClassPolicy, true, bounce.ScopeNone, "5.1.7"},
		{"bad sender system", 550, "5.1.8", "sender domain", bounce.ClassPolicy, true, bounce.ScopeNone, "5.1.8"},
		{"mailbox disabled", 550, "5.2.1", "account disabled", bounce.ClassHard, true, bounce.ScopeTenant, "5.2.1"},
		{"mailbox full", 552, "5.2.2", "mailbox full", bounce.ClassSoft, true, bounce.ScopeNone, "5.2.2"},
		{"mailbox other unknown user", 550, "5.2.0", "no such user here", bounce.ClassHard, true, bounce.ScopeTenant, "5.2.0"},
		{"mailbox other", 550, "5.2.0", "mailbox problem", bounce.ClassSoft, true, bounce.ScopeNone, "5.2.0"},
		{"too long for mailbox", 552, "5.2.3", "too long", bounce.ClassPolicy, true, bounce.ScopeNone, "5.2.3"},
		{"system full", 452, "4.3.1", "insufficient system storage", bounce.ClassSoft, false, bounce.ScopeNone, "4.3.1"},
		{"too big", 552, "5.3.4", "message size exceeds", bounce.ClassPolicy, true, bounce.ScopeNone, "5.3.4"},
		{"routing", 550, "5.4.4", "unable to route", bounce.ClassHard, true, bounce.ScopeTenant, "5.4.4"},
		{"routing temp", 451, "4.4.4", "unable to route", bounce.ClassSoft, false, bounce.ScopeNone, "4.4.4"},
		{"network timeout", 451, "4.4.2", "connection dropped", bounce.ClassSoft, false, bounce.ScopeNone, "4.4.2"},
		{"protocol", 554, "5.5.0", "syntax", bounce.ClassSoft, true, bounce.ScopeNone, "5.5.0"},
		{"content", 554, "5.6.0", "message content rejected", bounce.ClassPolicy, true, bounce.ScopeNone, "5.6.0"},
		{"spamhaus", 554, "5.7.1", "Service unavailable; client host blocked using zen.spamhaus.org", bounce.ClassBlock, true, bounce.ScopeNone, "5.7.1"},
		{"571 unknown user", 550, "5.7.1", "recipient unknown", bounce.ClassHard, true, bounce.ScopeTenant, "5.7.1"},
		{"571 relay denied", 550, "5.7.1", "relaying denied", bounce.ClassPolicy, true, bounce.ScopeNone, "5.7.1"},
		{"dmarc", 550, "5.7.26", "unauthenticated email is not accepted", bounce.ClassPolicy, true, bounce.ScopeNone, "5.7.26"},
		{"ptr", 550, "5.7.25", "reverse DNS", bounce.ClassPolicy, true, bounce.ScopeNone, "5.7.25"},
		{"flood", 450, "4.7.28", "flood", bounce.ClassBlock, false, bounce.ScopeNone, "4.7.28"},
		{"gmail rate limit", 421, "4.7.0", "Our system has detected an unusual rate of unsolicited mail", bounce.ClassBlock, false, bounce.ScopeNone, "4.7.0"},
		{"throttled", 421, "4.7.0", "throttled, try again later", bounce.ClassBlock, false, bounce.ScopeNone, "4.7.0"},
		{"security other", 550, "5.7.0", "denied", bounce.ClassPolicy, true, bounce.ScopeNone, "5.7.0"},
		{"other with unknown user", 550, "5.0.0", "user unknown", bounce.ClassHard, true, bounce.ScopeTenant, "5.0.0"},
		{"other", 550, "5.0.0", "rejected", bounce.ClassPolicy, true, bounce.ScopeNone, "5.0.0"},
		{"bare 550 user", 550, "", "No such user here", bounce.ClassHard, true, bounce.ScopeTenant, ""},
		{"bare 552 quota", 552, "", "Quota exceeded", bounce.ClassSoft, true, bounce.ScopeNone, ""},
		{"bare 554 blocklisted", 554, "", "your IP is listed on a DNSBL", bounce.ClassBlock, true, bounce.ScopeNone, ""},
		{"bare 554", 554, "", "transaction failed", bounce.ClassPolicy, true, bounce.ScopeNone, ""},
		{"bare 451", 451, "", "local error", bounce.ClassSoft, false, bounce.ScopeNone, ""},
		{"bare 450 unknown user", 450, "", "user unknown", bounce.ClassSoft, false, bounce.ScopeNone, ""},
		{"no reply timeout", 0, "", "connection timed out", bounce.ClassSoft, false, bounce.ScopeNone, ""},
		{"no reply but permanent status", 0, "5.1.1", "", bounce.ClassHard, true, bounce.ScopeGlobal, "5.1.1"},
		{"success status ignored", 550, "2.0.0", "user unknown", bounce.ClassHard, true, bounce.ScopeTenant, ""},
		{"malformed status", 550, "5.x.1", "rejected", bounce.ClassPolicy, true, bounce.ScopeNone, ""},
		{"undefined subject", 550, "5.9.0", "something", bounce.ClassPolicy, true, bounce.ScopeNone, "5.9.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := bounce.Classify(tc.code, tc.enhanced, tc.text)
			assert.Equal(t, tc.class, got.Class)
			assert.Equal(t, tc.perm, got.Permanent)
			assert.Equal(t, tc.scope, got.Scope)
			assert.Equal(t, tc.status, got.Enhanced)
		})
	}
}

func TestParseStatus(t *testing.T) {
	t.Parallel()
	good := map[string]bounce.Status{
		"5.1.1": {5, 1, 1}, "4.7.28": {4, 7, 28}, "2.0.0": {2, 0, 0}, "5.123.456": {5, 123, 456},
	}
	for in, want := range good {
		got, ok := bounce.ParseStatus(in)
		require.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "5.1", "5.1.1.1", "3.1.1", "5..1", "5.1.1000", "5.+1.1", "5.-1.1", "a.b.c"} {
		_, ok := bounce.ParseStatus(in)
		assert.False(t, ok, in)
	}
	_, ok := bounce.FindStatus("user unknown 5.1.1")
	assert.False(t, ok, "only the first two fields are searched")
	st, ok := bounce.FindStatus("5.2.2: mailbox full")
	require.True(t, ok)
	assert.Equal(t, "5.2.2", st.String())
}

// FuzzClassify checks that classification is total, consistent and never
// suppresses on a temporary failure.
func FuzzClassify(f *testing.F) {
	f.Add(550, "5.1.1", "user unknown")
	f.Add(421, "", "4.7.0 try again later")
	f.Add(0, "", "")
	f.Add(554, "5.7.1", "blocked using spamhaus")
	f.Fuzz(func(t *testing.T, code int, enhanced, text string) {
		classification := bounce.Classify(code, enhanced, text)
		switch classification.Class {
		case bounce.ClassHard, bounce.ClassSoft, bounce.ClassBlock, bounce.ClassPolicy:
		default:
			t.Fatalf("unknown class %q", classification.Class)
		}
		if !classification.Permanent {
			require.NotEqual(t, bounce.ClassHard, classification.Class)
			require.Equal(t, bounce.ScopeNone, classification.Scope)
		}
		if classification.Scope != bounce.ScopeNone {
			require.Equal(t, bounce.ClassHard, classification.Class)
		}
		if classification.Enhanced != "" {
			st, ok := bounce.ParseStatus(classification.Enhanced)
			require.True(t, ok)
			require.NotEqual(t, 2, st.Class)
			require.False(t, strings.ContainsAny(classification.Enhanced, " \t"))
		}
		require.Equal(t, classification, bounce.Classify(code, enhanced, text), "deterministic")
	})
}
