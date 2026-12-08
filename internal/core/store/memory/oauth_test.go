package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/memory"
)

func TestOAuthContract(t *testing.T) {
	t.Parallel()
	porttest.RunOAuthStoreSuite(t, func(*testing.T) (ports.OAuthStore, ports.IdentityStore) {
		id := memory.NewIdentity(memory.New().Stores().Organizations)
		return memory.NewOAuth(id), id
	})
}

func TestOAuthCanceledContext(t *testing.T) {
	t.Parallel()
	s := memory.NewOAuth(memory.NewIdentity(nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.GetOAuthClient(ctx, "ocl_x")
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.PurgeOAuth(t.Context(), ports.OAuthPurge{})
	require.Error(t, err, "a purge needs a limit")
	_, err = s.RevokeOAuthGrant(t.Context(), "usr_x", "ogr_x", time.Unix(1, 0), "")
	require.ErrorIs(t, err, model.ErrInvalid)
}
