//go:build integration

package postgres_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	blobpg "github.com/meghrazchi/concord/internal/core/blob/postgres"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

var server *pgtest.Server

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	logger := slog.New(slog.DiscardHandler)
	s, err := pgtest.Start(ctx, func(ctx context.Context, dsn string) error { return storepg.Migrate(ctx, dsn, logger) })
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	server = s
	code := m.Run()
	s.Close()
	os.Exit(code)
}

func newBlobs(t *testing.T) (*blobpg.Store, string) {
	t.Helper()
	db := server.NewDatabase(t)
	pool := pgtest.Pool(t, server.AppDSN(db))
	return blobpg.New(pool, clock.Real{}, 0), db
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunBlobStoreSuite(t, func(t *testing.T) ports.BlobStore {
		t.Helper()
		blobs, _ := newBlobs(t)
		return blobs
	})
}

func TestBlobsAreUnderRowLevelSecurity(t *testing.T) {
	t.Parallel()
	blobs, db := newBlobs(t)
	org := model.NewOrgID(model.UUID{1, 2, 3})
	_, err := blobs.Put(t.Context(), org, "mime/raw.eml", bytes.NewReader([]byte("secret body")), 1<<10)
	require.NoError(t, err)

	app := pgtest.Pool(t, server.AppDSN(db))
	var n int
	require.NoError(t, app.QueryRow(t.Context(), "SELECT count(*) FROM message_blobs").Scan(&n))
	assert.Zero(t, n, "concord_app without a tenant sees no blob")
	super := pgtest.Pool(t, server.SuperDSN(db))
	require.NoError(t, super.QueryRow(t.Context(), "SELECT count(*) FROM message_blobs").Scan(&n))
	assert.Equal(t, 1, n)

	_, err = blobs.Get(t.Context(), "org_malformed", "mime/raw.eml")
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, blobs.Delete(t.Context(), "", "mime/raw.eml"), model.ErrNotFound)
}
