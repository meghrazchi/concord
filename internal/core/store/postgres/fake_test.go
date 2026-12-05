package postgres

import (
	"context"
	"strconv"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeTx is a pgx.Tx without a server, for exercising a transaction view's
// control flow in unit tests. Every statement succeeds with rows affected
// rows; single-row queries fail with rowErr (pgx.ErrNoRows by default) or
// succeed without touching their destinations; multi-row queries return no
// rows.
type fakeTx struct {
	pgx.Tx // unimplemented methods panic

	rows     int64
	rowErr   error
	execErr  error
	beginErr error
	commits  atomic.Int64
	rollback atomic.Int64
}

func newFakeTx() *fakeTx { return &fakeTx{rowErr: pgx.ErrNoRows} }

func (f *fakeTx) Begin(context.Context) (pgx.Tx, error) {
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	return f, nil
}

func (f *fakeTx) Commit(context.Context) error { f.commits.Add(1); return nil }

func (f *fakeTx) Rollback(context.Context) error { f.rollback.Add(1); return nil }

func (f *fakeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE " + strconv.FormatInt(f.rows, 10)), f.execErr
}

func (f *fakeTx) Query(context.Context, string, ...any) (pgx.Rows, error) { return &fakeRows{}, nil }

func (f *fakeTx) QueryRow(context.Context, string, ...any) pgx.Row { return fakeRow{err: f.rowErr} }

func (f *fakeTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	return &fakeBatchResults{tx: f, n: b.Len()}
}

type fakeRow struct{ err error }

func (r fakeRow) Scan(...any) error { return r.err }

type fakeRows struct{ pgx.Rows }

func (*fakeRows) Close()                                       {}
func (*fakeRows) Err() error                                   { return nil }
func (*fakeRows) Next() bool                                   { return false }
func (*fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("SELECT 0") }
func (*fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }

type fakeBatchResults struct {
	pgx.BatchResults
	tx *fakeTx
	n  int
}

func (b *fakeBatchResults) Exec() (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("INSERT 0 1"), b.tx.execErr
}

func (b *fakeBatchResults) Close() error { return nil }
