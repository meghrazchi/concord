package storedb_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// The generated code is exercised against PostgreSQL by the driver's
// integration tests. This test only drives every generated method over a fake
// connection so that scanning and batching code is compiled and run in unit
// builds, and checks that errors propagate.

type fakeDB struct{ err error }

func (f fakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE 1"), f.err
}

func (f fakeDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &fakeRows{left: 1}, nil
}

func (f fakeDB) QueryRow(context.Context, string, ...any) pgx.Row { return fakeRow(f) }

func (f fakeDB) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return fakeBatch(f) }

type fakeRow struct{ err error }

func (r fakeRow) Scan(...any) error { return r.err }

type fakeRows struct {
	pgx.Rows
	left int
}

func (r *fakeRows) Next() bool {
	r.left--
	return r.left >= 0
}
func (*fakeRows) Scan(...any) error { return nil }
func (*fakeRows) Close()            {}
func (*fakeRows) Err() error        { return nil }

type fakeBatch struct{ err error }

func (fakeBatch) Tx() pgx.Tx { return nil }

func (b fakeBatch) Exec() (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("INSERT 0 1"), b.err
}
func (fakeBatch) Query() (pgx.Rows, error) { return nil, errors.New("unused") }
func (fakeBatch) QueryRow() pgx.Row        { return fakeRow{} }
func (fakeBatch) Close() error             { return nil }

// callAll invokes every method of q with zero arguments (a one-element slice
// for batch methods) and returns the error results.
func callAll(t *testing.T, q *storedb.Queries) map[string]error {
	t.Helper()
	out := map[string]error{}
	queriesValue := reflect.ValueOf(q)
	errType := reflect.TypeFor[error]()
	for i := range queriesValue.NumMethod() {
		method := queriesValue.Type().Method(i)
		if method.Name == "WithTx" || method.Name == "DB" { // not queries
			continue
		}
		ft := method.Type
		args := []reflect.Value{reflect.ValueOf(t.Context())}
		for a := 2; a < ft.NumIn(); a++ {
			in := ft.In(a)
			arg := reflect.New(in).Elem()
			if in.Kind() == reflect.Slice {
				arg = reflect.MakeSlice(in, 1, 1)
			}
			args = append(args, arg)
		}
		res := queriesValue.Method(i).Call(args)
		var err error
		if last := res[len(res)-1]; last.Type() == errType {
			if !last.IsNil() {
				err = last.Interface().(error)
			}
		} else { // batch results
			br := last
			if exec := br.MethodByName("Exec"); exec.IsValid() {
				exec.Call([]reflect.Value{reflect.ValueOf(func(_ int, e error) {
					if e != nil {
						err = e
					}
				})})
			}
			closeRes := br.MethodByName("Close").Call(nil)
			if !closeRes[0].IsNil() && err == nil {
				err = closeRes[0].Interface().(error)
			}
		}
		out[method.Name] = err
	}
	return out
}

func TestGeneratedQueries(t *testing.T) {
	t.Parallel()
	ok := callAll(t, storedb.New(fakeDB{}))
	require.NotEmpty(t, ok)
	for name, err := range ok {
		require.NoError(t, err, name)
	}

	boom := errors.New("boom")
	failed := callAll(t, storedb.New(fakeDB{err: boom}))
	for name, err := range failed {
		require.ErrorIs(t, err, boom, name)
	}

	var _ storedb.Querier = storedb.New(fakeDB{})
	assert.NotNil(t, storedb.New(nil).WithTx(nil))
}
