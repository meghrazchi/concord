package app_test

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

func TestWireDKIMRotator(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DKIMRotation = true
	core, _ := wired(t, cfg)
	assert.NotNil(t, core.Rotator, "the rotator runs when enabled and keys are configured")

	cfg.DKIMRotation = false
	core, _ = wired(t, cfg)
	assert.Nil(t, core.Rotator, "CONCORD_DKIM_ROTATION=false")

	cfg = memoryConfig()
	cfg.DKIMRotation = true
	cfg.KeysDriver = ""
	d, err := app.Build(t.Context(), cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close(context.Background())) })
	core, err = app.Wire(cfg, d, logging.New(io.Discard, logging.Options{}))
	require.NoError(t, err)
	assert.Nil(t, core.Rotator, "no key manager, no DKIM keys to rotate")
}
