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
	r := static.New()

	_, err := r.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupCNAME(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	r.SetTXT("ACME.test.", "v=spf1 -all", "other")
	got, err := r.LookupTXT(ctx, "acme.TEST")
	require.NoError(t, err)
	assert.Equal(t, []string{"v=spf1 -all", "other"}, got)

	r.SetMX("acme.test", model.MX{Host: "mx2.example.", Preference: 20}, model.MX{Host: "mx1.example", Preference: 10})
	mx, err := r.LookupMX(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.MX{{Host: "mx1.example", Preference: 10}, {Host: "mx2.example", Preference: 20}}, mx)

	r.SetCNAME("bounce.acme.test", "bounce.example.")
	c, err := r.LookupCNAME(ctx, "bounce.acme.test")
	require.NoError(t, err)
	assert.Equal(t, "bounce.example", c)

	r.SetError("acme.test", model.ErrUnavailable)
	_, err = r.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = r.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, err = r.LookupCNAME(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	r.SetError("acme.test", nil)

	r.SetTXT("acme.test")
	r.SetMX("acme.test")
	r.SetCNAME("bounce.acme.test", "")
	_, err = r.LookupTXT(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupMX(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	_, err = r.LookupCNAME(ctx, "bounce.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = r.LookupTXT(canceled, "acme.test")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 12, r.Lookups(), "canceled lookups are not served")
}

func TestLookupIP(t *testing.T) {
	t.Parallel()
	r := static.New()
	ctx := t.Context()
	_, err := r.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
	want := []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("2606:4700::1")}
	r.SetIP("Hooks.acme.test.", want...)
	got, err := r.LookupIP(ctx, "hooks.acme.test")
	require.NoError(t, err)
	assert.Equal(t, want, got)
	r.SetError("hooks.acme.test", model.ErrUnavailable)
	_, err = r.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	r.SetError("hooks.acme.test", nil)
	r.SetIP("hooks.acme.test")
	_, err = r.LookupIP(ctx, "hooks.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)
}
