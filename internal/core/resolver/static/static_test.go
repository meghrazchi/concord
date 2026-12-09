package static_test

import (
	"context"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

func TestResolver(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	resolver := static.New()

	_, err := resolver.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = resolver.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = resolver.LookupCNAME(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	resolver.SetTXT("ACME.test.", "v=spf1 -all", "other")
	got, err := resolver.LookupTXT(ctx, "acme.TEST")
	require.NoError(t, err)
	assert.Equal(t, []string{"v=spf1 -all", "other"}, got)

	resolver.SetMX("acme.test", model.MX{Host: "mx2.example.", Preference: 20}, model.MX{Host: "mx1.example", Preference: 10})
	mx, err := resolver.LookupMX(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.MX{{Host: "mx1.example", Preference: 10}, {Host: "mx2.example", Preference: 20}}, mx)

	resolver.SetCNAME("bounce.acme.test", "bounce.example.")
	c, err := resolver.LookupCNAME(ctx, "bounce.acme.test")
	require.NoError(t, err)
	assert.Equal(t, "bounce.example", c)

	resolver.SetError("acme.test", model.ErrUnavailable)
	_, err = resolver.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = resolver.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = resolver.LookupCNAME(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	resolver.SetError("acme.test", nil)

	resolver.SetTXT("acme.test")
	resolver.SetMX("acme.test")
	resolver.SetCNAME("bounce.acme.test", "")
	_, err = resolver.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = resolver.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = resolver.LookupCNAME(ctx, "bounce.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = resolver.LookupTXT(canceled, "acme.test")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 12, resolver.Lookups(), "canceled lookups are not served")
}

func TestLookupIP(t *testing.T) {
	t.Parallel()
	resolver := static.New()
	ctx := t.Context()
	_, err := resolver.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	want := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700::1")}
	resolver.SetIP("Hooks.acme.test.", want...)
	got, err := resolver.LookupIP(ctx, "hooks.acme.test")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	resolver.SetError("hooks.acme.test", model.ErrUnavailable)
	_, err = resolver.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	resolver.SetError("hooks.acme.test", nil)
	resolver.SetIP("hooks.acme.test")
	_, err = resolver.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
}
