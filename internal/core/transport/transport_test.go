package transport_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/transport"
)

func TestOutcomeForCode(t *testing.T) {
	t.Parallel()
	cases := map[int]transport.Outcome{
		250: transport.OutcomeSent, 251: transport.OutcomeSent, 421: transport.OutcomeDeferred,
		451: transport.OutcomeDeferred, 550: transport.OutcomeBounced, 554: transport.OutcomeBounced,
		0: transport.OutcomeDeferred, 354: transport.OutcomeDeferred,
	}
	for code, want := range cases {
		assert.Equal(t, want, transport.OutcomeForCode(code), code)
	}
}

func TestHardBounce(t *testing.T) {
	t.Parallel()
	assert.True(t, transport.Result{Outcome: transport.OutcomeBounced, Enhanced: "5.1.1"}.HardBounce())
	assert.False(t, transport.Result{Outcome: transport.OutcomeBounced, Enhanced: "5.7.1"}.HardBounce())
	assert.False(t, transport.Result{Outcome: transport.OutcomeDeferred, Enhanced: "4.1.1"}.HardBounce())
}

func TestSanitizeDetail(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"  user \r\n unknown\t":   "user unknown",
		"café\x00":                "caf??",
		"":                        "",
		strings.Repeat("a", 300):  strings.Repeat("a", 200),
		strings.Repeat("ab ", 99): strings.TrimSpace(strings.Repeat("ab ", 67))[:200],
	}
	for in, want := range cases {
		assert.Equal(t, want, transport.SanitizeDetail(in))
	}
}

func FuzzSanitizeDetail(f *testing.F) {
	for _, s := range []string{"550 5.1.1 <a@b> unknown", "\r\n\x00", "éé"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := transport.SanitizeDetail(s)
		assert.LessOrEqual(t, len(out), 200)
		for i := range len(out) {
			assert.True(t, out[i] >= 0x20 && out[i] <= 0x7e)
		}
		assert.NotContains(t, out, "  ")
	})
}
