package static_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

func TestLookupSRV(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	resolver := static.New()

	_, err := resolver.LookupSRV(ctx, "_imaps._tcp.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	resolver.SetSRV("_IMAPS._tcp.ACME.test.",
		model.SRV{Target: "backup.example.", Priority: 20, Weight: 1, Port: 993},
		model.SRV{Target: "IMAP.Example.", Priority: 10, Weight: 1, Port: 993},
	)
	got, err := resolver.LookupSRV(ctx, "_imaps._tcp.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{
		{Target: "imap.example", Priority: 10, Weight: 1, Port: 993},
		{Target: "backup.example", Priority: 20, Weight: 1, Port: 993},
	}, got, "sorted by priority, targets normalized")

	resolver.SetSRV("_imap._tcp.acme.test", model.SRV{Target: "."})
	got, err = resolver.LookupSRV(ctx, "_imap._tcp.acme.test")
	require.NoError(t, err)
	assert.Equal(t, []model.SRV{{Target: "."}}, got, "the null target stays a dot")

	resolver.SetError("_imaps._tcp.acme.test", model.ErrUnavailable)
	_, err = resolver.LookupSRV(ctx, "_imaps._tcp.acme.test")
	require.ErrorIs(t, err, model.ErrUnavailable)
	resolver.SetError("_imaps._tcp.acme.test", nil)

	resolver.SetSRV("_imaps._tcp.acme.test")
	_, err = resolver.LookupSRV(ctx, "_imaps._tcp.acme.test")
	require.ErrorIs(t, err, model.ErrNotFound)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = resolver.LookupSRV(canceled, "_imap._tcp.acme.test")
	require.ErrorIs(t, err, context.Canceled)
}
