package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

func TestParseSPF(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in    string
		ok    bool
		terms int
	}{
		{"v=spf1 -all", true, 1},
		{"V=SPF1 include:_spf.google.com ~all", true, 2},
		{"v=spf1", true, 0},
		{"v=spf1 ip4:192.0.2.0/24 ip6:2001:db8::/32 a mx/24 a:mail.acme.com/24 ptr exists:%{i}.x.example ?all", true, 8},
		{"v=spf1 redirect=_spf.acme.com", true, 1},
		{"v=spf1 exp=explain.acme.com -all", true, 2},
		{"v=spf1 unknown-mod=x -all", true, 2},
		{"v=spf10 -all", false, 0},
		{"spf1 -all", false, 0},
		{"v=spf1 include -all", false, 0},
		{"v=spf1 include: -all", false, 0},
		{"v=spf1 foo -all", false, 0},
		{"v=spf1 all:x", false, 0},
		{"v=spf1 + -all", false, 0},
		{"v=spf1 1bad=x", false, 0},
		{"v=spf1 b@d=x", false, 0},
		{"v=spf1 ip4", false, 0},
		{"v=spf1 " + strings.Repeat("a ", 257), false, 0},
		{"v=spf1 " + strings.Repeat("a", 5000), false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.in[:min(len(tt.in), 40)], func(t *testing.T) {
			t.Parallel()
			rec, err := parseSPF(tt.in)
			if !tt.ok {
				require.ErrorIs(t, err, errSPFSyntax)
				return
			}
			require.NoError(t, err)
			assert.Len(t, rec.terms, tt.terms)
		})
	}
	rec, err := parseSPF("v=spf1 include:SPF.Concord.Example. +all")
	require.NoError(t, err)
	assert.True(t, rec.includes("spf.concord.example"))
	assert.True(t, rec.passAll())
	assert.True(t, rec.hasAll())
	assert.Empty(t, rec.redirect())
}

func TestWithInclude(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "v=spf1 mx include:spf.x ~all", withInclude("v=spf1 mx ~all", "spf.x"))
	assert.Equal(t, "v=spf1 include:spf.x redirect=a.b", withInclude("v=spf1 redirect=a.b", "spf.x"))
	assert.Equal(t, "v=spf1 mx include:spf.x", withInclude("v=spf1 mx", "spf.x"))
}

func TestSPFCount(t *testing.T) {
	t.Parallel()
	resolver := static.New()
	resolver.SetTXT("one.test", "v=spf1 ip4:192.0.2.1 -all")
	resolver.SetTXT("three.test", "v=spf1 a mx include:one.test -all")
	resolver.SetTXT("loop-a.test", "v=spf1 include:loop-b.test -all")
	resolver.SetTXT("loop-b.test", "v=spf1 include:loop-a.test -all")
	resolver.SetTXT("none.test", "not spf")
	resolver.SetTXT("dup.test", "v=spf1 -all", "v=spf1 ~all")
	resolver.SetTXT("bad.test", "v=spf1 bogus")
	resolver.SetError("temp.test", model.ErrUnavailable)
	resolver.SetTXT("redir.test", "v=spf1 redirect=three.test")
	nine := make([]string, 0, 9)
	for range 9 {
		nine = append(nine, "a")
	}
	tests := []struct {
		rec     string
		want    int
		wantErr error
	}{
		{"v=spf1 ip4:192.0.2.0/24 -all", 0, nil},
		{"v=spf1 include:one.test -all", 1, nil},
		{"v=spf1 include:three.test -all", 4, nil},
		{"v=spf1 redirect=redir.test", 5, nil},
		{"v=spf1 redirect=three.test -all", 0, nil},
		{"v=spf1 include:%{d}.macro.test -all", 1, nil},
		{"v=spf1 " + strings.Join(nine, " ") + " include:one.test -all", 10, nil},
		{"v=spf1 " + strings.Join(nine, " ") + " include:three.test -all", 0, errSPFTooMany},
		{"v=spf1 include:loop-a.test -all", 0, errSPFTooMany},
		{"v=spf1 include:missing.test -all", 0, errSPFNone},
		{"v=spf1 include:none.test -all", 0, errSPFNone},
		{"v=spf1 include:dup.test -all", 0, errSPFMultiple},
		{"v=spf1 include:bad.test -all", 0, errSPFSyntax},
		{"v=spf1 include:temp.test -all", 0, model.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.rec, func(t *testing.T) {
			t.Parallel()
			rec, err := parseSPF(tt.rec)
			require.NoError(t, err)
			c := &spfCounter{r: resolver}
			err = c.count(t.Context(), rec)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, c.lookups)
		})
	}
}

func FuzzParseSPF(f *testing.F) {
	for _, s := range []string{"v=spf1 -all", "v=spf1 include:a.b ~all", "v=spf1 redirect=x", "v=spf1 a:%{d} ?all", "v=spf1 +"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		rec, err := parseSPF(in)
		if err != nil {
			require.ErrorIs(t, err, errSPFSyntax)
			return
		}
		require.True(t, hasSPFVersion(in))
		require.LessOrEqual(t, len(rec.terms), maxSPFTerms)
		for _, term := range rec.terms {
			if term.modifier {
				require.True(t, validSPFName(term.name))
			} else {
				require.True(t, spfMechanisms[term.name], term.name)
				require.Contains(t, "+-~?", string(term.qualifier))
			}
		}
	})
}

// FuzzSPFCount checks that counting terminates within the lookup limit for
// any record graph.
func FuzzSPFCount(f *testing.F) {
	f.Add("include:b.test a", "include:a.test mx")
	f.Add("redirect=b.test", "redirect=a.test")
	f.Fuzz(func(t *testing.T, a, b string) {
		r := static.New()
		r.SetTXT("a.test", "v=spf1 "+a)
		r.SetTXT("b.test", "v=spf1 "+b)
		rec, err := parseSPF("v=spf1 include:a.test " + b)
		if err != nil {
			return
		}
		c := &spfCounter{r: r}
		_ = c.count(t.Context(), rec)
		require.LessOrEqual(t, c.lookups, MaxSPFLookups+1)
		require.LessOrEqual(t, r.Lookups(), MaxSPFLookups+1)
	})
}
