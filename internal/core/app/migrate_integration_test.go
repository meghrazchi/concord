//go:build integration

package app_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
)

// TestMigrateWithMinimalEnvironment runs "concord-core migrate up" against a
// real PostgreSQL as concord_migrator with only the variables of
// docs/DEPLOYMENT.md §5 (prod, no KEKs, tokens, S3 or drivers), twice: the
// second run finds the schema up to date.
func TestMigrateWithMinimalEnvironment(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	runs := 0
	srv, err := pgtest.Start(ctx, func(ctx context.Context, dsn string) error {
		env := map[string]string{"CONCORD_ENV": "prod", "CONCORD_DATABASE_URL": dsn}
		for range 2 {
			code, out, errOut := runExact(ctx, env, "migrate", "up")
			require.Equal(t, 0, code, "stdout:\n%s\nstderr:\n%s", out, errOut)
			runs++
		}
		return nil
	})
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	require.Equal(t, 2, runs)
}
