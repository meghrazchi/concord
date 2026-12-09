// Package postgres is the PostgreSQL driver of ports.BlobStore
// (CONCORD_BLOB_DRIVER=postgres): raw message content is kept in the
// message_blobs table of the Mail Core database, one bytea row per (tenant,
// key), under the same row-level security as every tenant table. It suits
// single-node and small deployments; large ones use S3-compatible object
// storage. The table is created by the store migrations
// (internal/core/store/postgres).
//
//nolint:wrapcheck // storedb errors are returned to storepg.TenantTx, which translates them.
package postgres

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	blobmemory "github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	storepg "github.com/meghrazchi/concord/internal/core/store/postgres"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// Name is the driver name used in CONCORD_BLOB_DRIVER.
const Name = storepg.Name

// DefaultStatementTimeout bounds one blob statement; content up to the
// message size limit (25 MiB by default) moves in one statement.
const DefaultStatementTimeout = 30 * time.Second

// Store implements ports.BlobStore over a pool connected as concord_app.
type Store struct {
	pool    *pgxpool.Pool
	clock   clock.Clock
	timeout time.Duration
}

var _ ports.BlobStore = (*Store)(nil)

// New returns a Store. statementTimeout <= 0 means DefaultStatementTimeout.
// The caller owns the pool.
func New(pool *pgxpool.Pool, clk clock.Clock, statementTimeout time.Duration) *Store {
	if statementTimeout <= 0 {
		statementTimeout = DefaultStatementTimeout
	}
	return &Store{pool: pool, clock: clk, timeout: statementTimeout}
}

// Put implements ports.BlobStore. The content is read fully (bounded by
// maxBytes) before anything is written, so a failing reader or an oversized
// body stores nothing.
func (s *Store) Put(ctx context.Context, orgID model.OrgID, key string, content io.Reader, maxBytes int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("blob postgres: %w", err)
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return 0, err
	}
	if maxBytes <= 0 {
		return 0, model.Invalid("max_bytes", "must be positive")
	}
	if err := blobmemory.ValidateKey(key); err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(content, maxBytes+1))
	if err != nil {
		return 0, fmt.Errorf("blob postgres: read content: %w", err)
	}
	if n > maxBytes {
		return 0, model.Invalid("content", fmt.Sprintf("exceeds %d bytes", maxBytes))
	}
	err = storepg.TenantTx(ctx, s.pool, orgID, s.timeout, func(q *storedb.Queries) error {
		stored, err := q.PutBlob(ctx, storedb.PutBlobParams{
			OrgID: org, BlobKey: key, Content: buf.Bytes(), SizeBytes: n, CreatedAt: s.clock.Now(),
		})
		if err == nil && stored == 0 {
			return fmt.Errorf("blob postgres: key exists: %w", model.ErrConflict)
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("blob postgres: put: %w", err)
	}
	return n, nil
}

// Get implements ports.BlobStore. The content is read into memory; the
// returned reader does not hold a connection.
func (s *Store) Get(ctx context.Context, orgID model.OrgID, key string) (io.ReadCloser, error) {
	org, err := lookup(ctx, orgID, key)
	if err != nil {
		return nil, err
	}
	var content []byte
	err = storepg.TenantTx(ctx, s.pool, orgID, s.timeout, func(q *storedb.Queries) error {
		content, err = q.GetBlob(ctx, storedb.GetBlobParams{OrgID: org, BlobKey: key})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("blob postgres: get: %w", err)
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

// Delete implements ports.BlobStore.
func (s *Store) Delete(ctx context.Context, orgID model.OrgID, key string) error {
	org, err := lookup(ctx, orgID, key)
	if err != nil {
		return err
	}
	err = storepg.TenantTx(ctx, s.pool, orgID, s.timeout, func(q *storedb.Queries) error {
		n, err := q.DeleteBlob(ctx, storedb.DeleteBlobParams{OrgID: org, BlobKey: key})
		if err == nil && n == 0 {
			return fmt.Errorf("blob postgres: %w", model.ErrNotFound)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("blob postgres: delete: %w", err)
	}
	return nil
}

// lookup validates the arguments of Get and Delete. A malformed or empty
// orgID names no blob.
func lookup(ctx context.Context, orgID model.OrgID, key string) (uuid.UUID, error) {
	if err := ctx.Err(); err != nil {
		return uuid.Nil, fmt.Errorf("blob postgres: %w", err)
	}
	if err := blobmemory.ValidateKey(key); err != nil {
		return uuid.Nil, err
	}
	org, err := orgUUID(orgID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("blob postgres: %w", model.ErrNotFound)
	}
	return org, nil
}

func orgUUID(id model.OrgID) (uuid.UUID, error) {
	if id == "" {
		return uuid.Nil, model.Invalid("org_id", "required")
	}
	u, err := id.UUID()
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.UUID(u), nil
}
